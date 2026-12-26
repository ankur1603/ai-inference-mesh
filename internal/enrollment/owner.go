package enrollment

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/ownerkey"
	"ai-inference-mesh/internal/wgservice"
)

// OwnerSetup uses the directory identity for a stable service name, independent
// of an enrollment descriptor that may not yet exist during first setup.
func OwnerSetup(dir string, d cluster.WireGuardDirectory) wgservice.Setup {
	pub, _ := base64.StdEncoding.DecodeString(d.AuthorityKey)
	hash := sha256.Sum256(pub)
	return wgservice.Setup{Directory: d, ClusterID: hex.EncodeToString(hash[:]), StateDir: dir}
}
func OwnerGrant(k ed25519.PrivateKey, s wgservice.Setup, ip string, now time.Time, days int) (json.RawMessage, int64, error) {
	pub, err := base64.StdEncoding.Strict().DecodeString(s.PublicKey())
	if err != nil || len(pub) != 32 || !cluster.ValidWireGuardIP(ip) || !ownerkey.Valid(k) || base64.StdEncoding.EncodeToString(k[32:]) != s.Directory.AuthorityKey || s.ClusterID != OwnerSetup("", s.Directory).ClusterID {
		return nil, 0, errors.New("invalid WireGuard owner identity")
	}
	expires := now.Add(time.Duration(WireGuardGrantDays(days)) * 24 * time.Hour).Unix()
	data, err := json.Marshal(signRecord(k, "grant", grantBody{s.ClusterID, pub, ip, expires}))
	return data, expires, err
}

var ErrUnregistered = errors.New("the gateway rejected the owner identity. Ask the directory administrator to enable authenticated registration")

func CheckOwnerDirectory(ctx context.Context, client *http.Client, s wgservice.Setup, g json.RawMessage) error {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	body := struct {
		Grant  json.RawMessage
		Nonce  string
		Issued int64
	}{g, hex.EncodeToString(nonce), time.Now().UnixMilli()}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	sig, err := s.SignEnrollment(append([]byte("mesh-vpn/v1/lookup\x00"), raw...))
	if err != nil {
		return err
	}
	proof, err := json.Marshal(signedRecord[json.RawMessage]{raw, sig})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.Directory.PrimaryURL+"/v1/peers", bytes.NewReader(proof))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	c := *client
	c.Timeout = 12 * time.Second
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := c.Do(req)
	if err != nil {
		return errors.New("could not verify the WireGuard directory")
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusForbidden {
		return ErrUnregistered
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("WireGuard directory verification returned HTTP %d", res.StatusCode)
	}
	if tok, e := json.NewDecoder(res.Body).Token(); e != nil || tok != json.Delim('[') {
		return errors.New("unexpected WireGuard directory response")
	}
	return nil
}
