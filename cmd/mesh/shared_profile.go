package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"ai-inference-mesh/internal/cluster"
)

// Activation keeps legacy credentials and cache paths unchanged. A receipt
// records local consent only. The companion always verifies current approval.
const sharedFile = "shared-connection-v1.json"

type sharingReceipt struct {
	Version int
	Mesh    string
}

func sharedSelection(dir string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, sharedFile))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var saved sharingReceipt
	if json.Unmarshal(raw, &saved) != nil || saved.Version != 1 || saved.Mesh == "" || saved.Mesh != (&devicePortal{dir: dir}).primaryID() {
		return "", errors.New("shared connection approval belongs to another profile")
	}
	return saved.Mesh, nil
}

type companionControl interface {
	Call(context.Context, string, string, string) (string, error)
}
type sharedDesktop struct {
	service companionControl
	// Verify must authenticate the target mesh over the selected transport.
	// A running service or an open socket alone is insufficient.
	verify func(context.Context, *devicePortal, string) error
}

// Only call on an inactive profile, after local consent and authenticated
// owner enrollment. Removing consent never exports or deletes a legacy key.
func (b *sharedDesktop) consent(ctx context.Context, dir, id string, enable bool) error {
	if id == "" || id != (&devicePortal{dir: dir}).primaryID() {
		return errors.New("unknown mesh")
	}
	path := filepath.Join(dir, sharedFile)
	if !enable {
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if b == nil || b.service == nil || b.verify == nil {
		return errors.New("shared connectivity unavailable")
	}
	if _, err := b.service.Call(ctx, "preflight", id, ""); err != nil {
		return err
	}
	raw, err := json.Marshal(sharingReceipt{1, id})
	if err != nil {
		return err
	}
	return cluster.WritePrivate(path, raw)
}

func (s *meshSwitcher) prepare(ctx context.Context, dir string) (string, string, error) {
	id, err := sharedSelection(dir)
	if err != nil || id == "" {
		return id, "", err
	}
	if s.shared == nil || s.shared.service == nil || s.shared.verify == nil {
		return "", "", errors.New("shared connectivity unavailable")
	}
	token, err := s.shared.service.Call(ctx, "preflight", id, "")
	if err == nil && token == "" {
		err = errors.New("missing handoff token")
	}
	return id, token, err
}

func (s *meshSwitcher) reopen(dir string) error {
	id, token, err := s.prepare(s.ctx, dir)
	if err != nil {
		return err
	}
	return s.activate(dir, id, token)
}

func (s *meshSwitcher) activate(dir, id, token string) error {
	if id == "" {
		return s.start(dir)
	}
	ctx, cancel := context.WithTimeout(s.ctx, 25*time.Second)
	defer cancel()
	call := s.shared.service.Call
	if _, err := call(ctx, "commit", id, token); err != nil {
		_, cleanup := call(s.ctx, "disconnect", "", "")
		return errors.Join(err, cleanup)
	}
	err := s.startMode(dir, id)
	if err == nil {
		_, err = call(ctx, "finish", id, token)
		if err == nil {
			return nil
		}
	}
	s.close()
	if _, undo := call(s.ctx, "rollback", id, token); undo != nil {
		_, stop := call(s.ctx, "disconnect", "", "")
		return errors.Join(err, undo, stop)
	}
	return err
}
func (s *meshSwitcher) detach(d *devicePortal, reusing bool) error {
	if !d.shared {
		return d.switchTunnel(false)
	}
	if reusing {
		return nil
	}
	_, err := s.shared.service.Call(s.ctx, "disconnect", "", "")
	return err
}
