package cluster

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestInviteBootstrapBindsAuthorityAndExpiry(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	var invite Invite
	invite.Body.WireGuard = true
	invite.Body.Endpoint = "https://10.77.40.10:8093"
	invite.Body.Directory = WireGuardDirectory{
		PrimaryURL: "https://seed.example.com", AuthorityKey: base64.StdEncoding.EncodeToString(public),
	}
	body := struct {
		Cluster string
		ID      string
		Address string
		Expires int64
	}{fingerprint(public), strings.Repeat("a", 64), "10.77.40.11", now.Add(time.Hour).Unix()}
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	signature := ed25519.Sign(private, append([]byte("mesh-vpn/v1/bootstrap-ticket\x00"), payload...))
	invite.Body.Bootstrap, err = json.Marshal(map[string]any{"body": body, "signature": signature})
	if err != nil {
		t.Fatal(err)
	}
	if expiry, err := invite.checkBootstrap(now); err != nil || expiry.Unix() != body.Expires {
		t.Fatalf("valid ticket failed: %v, %v", expiry, err)
	}
	if _, err := invite.checkBootstrap(now.Add(time.Hour)); err == nil {
		t.Fatal("accepted an expired ticket")
	}
	invite.Body.Bootstrap = []byte(strings.ReplaceAll(string(invite.Body.Bootstrap), ".11", ".12"))
	if _, err := invite.checkBootstrap(now); err == nil {
		t.Fatal("accepted a tampered address")
	}
}
