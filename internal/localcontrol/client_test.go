//go:build darwin || linux

package localcontrol

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestBridge(t *testing.T) {
	exe := os.Getenv("MESH_IPC_TEST_HELPER")
	if exe == "" {
		t.Skip("requires companion test binary")
	}
	raw, err := os.ReadFile("../federation/testdata/v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var suite struct {
		Samples map[string]struct {
			Proof struct {
				Pair struct{ Body struct{ Mesh string } }
			}
		}
	}
	if err = json.Unmarshal(raw, &suite); err != nil {
		t.Fatal(err)
	}
	a, b := suite.Samples["A"].Proof.Pair.Body.Mesh, suite.Samples["B"].Proof.Pair.Body.Mesh
	dir, err := os.MkdirTemp("/tmp", "mesh-ipc-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "bridge.sock")
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestBridgePeer$")
	cmd.Dir = os.Getenv("MESH_IPC_TEST_DIR")
	cmd.Env = append(os.Environ(), "MESH_IPC_TEST_SOCKET="+path)
	cmd.Stderr, cmd.Stdout = os.Stderr, os.Stdout
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	limit := time.Now().Add(10 * time.Second)
	for {
		if _, err = os.Stat(path); err == nil {
			break
		}
		if time.Now().After(limit) {
			t.Fatal("no socket")
		}
		time.Sleep(20 * time.Millisecond)
	}
	client := Client{Path: path, UID: uint32(os.Getuid())}
	call := func(action, id, token string) string {
		t.Helper()
		tok, err := client.Call(t.Context(), action, id, token)
		if err != nil {
			t.Fatal(action, err)
		}
		return tok
	}
	token := call("preflight", a, "")
	call("commit", a, token)
	call("finish", a, token)
	if _, err = client.Call(t.Context(), "commit", a, token); err == nil {
		t.Fatal("replayed transaction")
	}
	token = call("preflight", b, "")
	call("commit", b, token)
	call("rollback", b, token)
	call("disconnect", "", "")
	if err = cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}
