//go:build darwin || linux

package wgservice

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRenewRunningServiceDistinguishesLegacyFromRejection(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "mesh-renew-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "renew.sock")
	grant := json.RawMessage(`{"body":{"Address":"10.77.0.11"}}`)
	if handled, err := renewRunningService(t.Context(), path, grant); handled || err != nil {
		t.Fatalf("missing socket returned (%v, %v)", handled, err)
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	for _, result := range []string{"", "grant signature rejected"} {
		done := make(chan error, 1)
		go func() {
			_ = listener.SetDeadline(time.Now().Add(2 * time.Second))
			conn, err := listener.AcceptUnix()
			if err != nil {
				done <- err
				return
			}
			defer conn.Close()
			var got json.RawMessage
			if err := json.NewDecoder(conn).Decode(&got); err != nil {
				done <- err
				return
			}
			if string(got) != string(grant) {
				done <- fmt.Errorf("unexpected grant: %s", got)
				return
			}
			done <- json.NewEncoder(conn).Encode(result)
		}()
		handled, err := renewRunningService(t.Context(), path, grant)
		if e := <-done; e != nil {
			t.Fatal(e)
		}
		if !handled || result == "" && err != nil || result != "" && (err == nil || !strings.Contains(err.Error(), result)) {
			t.Fatalf("response %q returned (%v, %v)", result, handled, err)
		}
	}
}
