package enrollment

import (
	"ai-inference-mesh/internal/cluster"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func TestManagedOwnerProof(t *testing.T) {
	pub, k, _ := ed25519.GenerateKey(nil)
	device, secret, _ := ed25519.GenerateKey(nil)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg signedRecord[json.RawMessage]
		if r.Method != "POST" || r.URL.Path != "/v1/peers" || json.NewDecoder(r.Body).Decode(&msg) != nil || !ed25519.Verify(device, append([]byte("mesh-vpn/v1/lookup\x00"), msg.Body...), msg.Signature) {
			t.Error("invalid lookup")
			w.WriteHeader(403)
			return
		}
		var lookup struct {
			Grant  signedRecord[json.RawMessage]
			Nonce  string
			Issued int64
		}
		if json.Unmarshal(msg.Body, &lookup) != nil || len(lookup.Nonce) != 32 || !ed25519.Verify(pub, append([]byte("mesh-vpn/v1/grant\x00"), lookup.Grant.Body...), lookup.Grant.Signature) {
			t.Error("invalid grant")
			w.WriteHeader(403)
			return
		}
		w.Write([]byte("[]"))
	}))
	defer server.Close()
	s := OwnerSetup(t.TempDir(), cluster.WireGuardDirectory{PrimaryURL: server.URL, AuthorityKey: base64.StdEncoding.EncodeToString(pub)})
	b, _ := json.Marshal(map[string][]byte{"SigningKey": secret})
	if err := cluster.WritePrivate(filepath.Join(s.StateDir, "wireguard", s.ClusterID, "device.json"), b); err != nil {
		t.Fatal(err)
	}
	g, exp, err := OwnerGrant(k, s, "10.77.0.10", time.Now(), 0)
	if err != nil || exp <= time.Now().Add(23*time.Hour).Unix() {
		t.Fatal(err)
	}
	if err = CheckOwnerDirectory(t.Context(), server.Client(), s, g); err != nil {
		t.Fatal(err)
	}
	if _, _, err = OwnerGrant(secret, s, "10.77.0.10", time.Now(), 0); err == nil {
		t.Fatal("accepted unrelated authority")
	}
}
