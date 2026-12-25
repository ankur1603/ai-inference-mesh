package peerstage

import (
	"context"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"ai-inference-mesh/internal/inference"
)

// TestIOSMiddleStageRoute compares an iOS middle stage with the desktop reference.
func TestIOSMiddleStageRoute(t *testing.T) {
	ingress := os.Getenv("MESH_TEST_IOS_INGRESS")
	if ingress == "" {
		t.Skip("requires the iOS simulator stage fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	var creds Credentials
	if dir := os.Getenv("MESH_TEST_IOS_CREDENTIALS"); dir != "" {
		var err error
		creds, err = LoadCredentials(filepath.Join(dir, "ca.pem"), filepath.Join(dir, "peer.pem"), filepath.Join(dir, "peer.key"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(creds.Close)
	} else {
		creds = testQUICCredentials(t)
	}
	const model = "ios-qwen3-fixture"
	host := os.Getenv("MESH_TEST_IOS_DESKTOP_HOST")
	if host == "" {
		host = "127.0.0.1"
	}
	serve := func(socket string, rank int) string {
		t.Helper()
		if socket == "" {
			t.Fatal("missing fixture worker socket")
		}
		stageCtx, stop := context.WithCancel(ctx)
		registered := make(chan Registration, 1)
		done := make(chan error, 1)
		go func() {
			done <- Serve(stageCtx, net.JoinHostPort(host, "0"), socket, model, 1, creds, PeerIdentity{},
				nil, ContextAdmission{}, nil, func(reg Registration) error { registered <- reg; return nil })
		}()
		t.Cleanup(func() {
			stop()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Error("fixture stage did not stop")
			}
		})
		select {
		case reg := <-registered:
			if reg.Rank != rank {
				t.Fatalf("worker registered rank %d, expected %d", reg.Rank, rank)
			}
			return reg.Address
		case err := <-done:
			done <- err
			t.Fatalf("stage %d failed: %v", rank, err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return ""
	}

	head := serve(ingress, 0)
	tail := serve(os.Getenv("MESH_TEST_IOS_EGRESS"), 2)
	desktop := serve(os.Getenv("MESH_TEST_IOS_REFERENCE"), 1)
	mobile := os.Getenv("MESH_TEST_IOS_QUIC")
	if mobile == "" {
		mobile = serve(os.Getenv("MESH_TEST_IOS_MIDDLE"), 1)
	} else {
		if _, err := netip.ParseAddrPort(mobile); err != nil {
			t.Fatal(err)
		}
		untrusted := testQUICCredentials(t)
		check, stop := context.WithTimeout(ctx, 3*time.Second)
		foreign := probePeer(check, untrusted, StatusQuery{Model: model, Stages: 3}, 1, mobile, false)
		stop()
		if foreign.State == readyState || foreign.State == busyState {
			t.Fatalf("mobile stage answered a peer from another cluster: %+v", foreign)
		}
		live := probePeer(ctx, creds, StatusQuery{Model: model, Stages: 3}, 1, mobile, false)
		if live.State != readyState || live.Identity == nil || live.Identity.Worker == nil || live.Identity.Worker.OS != "ios" {
			t.Fatalf("expected a ready iOS peer with owner credentials, got %+v", live)
		}
		t.Log("mobile stage rejected the foreign peer and answered the enrolled owner")
	}

	generate := func(middle, prompt string) []inference.Event {
		t.Helper()
		router, err := NewRouter(model, []string{head, middle, tail}, creds, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		request := inference.Request{Messages: []inference.Message{{Role: "user", Content: prompt}}, MaxTokens: 5, TopP: 1}
		var events []inference.Event
		if err := router.Generate(ctx, request, func(event inference.Event) error {
			events = append(events, event)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if len(events) < 2 || events[len(events)-1].FinishReason == "" {
			t.Fatalf("expected multi-token generation to finish, got %+v", events)
		}
		return events
	}
	prompts := []string{"1 4 8 16 3", "7 6 3 9 2 11"}
	if os.Getenv("MESH_TEST_IOS_SINGLE_REQUEST") != "" {
		prompts = prompts[:1]
	}
	for _, prompt := range prompts {
		want := generate(desktop, prompt)
		got := generate(mobile, prompt)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("mobile route diverged for prompt %q: got %+v, want %+v", prompt, got, want)
		}
		t.Logf("mobile route matched the desktop route for %q across %d events", prompt, len(got))
	}
}
