package enrollment

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"
)

func TestRenewalKeepsExpiredRootIdentity(t *testing.T) {
	now := time.Now()
	_, key, _ := ed25519.GenerateKey(nil)
	_, other, _ := ed25519.GenerateKey(nil)
	root := func(k ed25519.PrivateKey, end time.Time) []byte {
		c := &x509.Certificate{Subject: pkix.Name{CommonName: "Mesh"}, SerialNumber: big.NewInt(end.Unix()), NotBefore: now.Add(-time.Hour), NotAfter: end, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
		der, err := x509.CreateCertificate(rand.Reader, c, c, k.Public(), k)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	}
	expired := root(key, now.Add(-time.Minute))
	valid := root(key, now.Add(time.Hour))
	unrelated := root(other, now.Add(time.Hour))
	if !renewedAuthority(expired, valid, now) {
		t.Fatal("rejected renewal")
	}
	for _, bad := range [][]byte{expired, unrelated, append(valid, unrelated...), nil} {
		if renewedAuthority(expired, bad, now) {
			t.Fatal("accepted invalid renewal")
		}
	}
	if renewedAuthority(valid, valid, now) {
		t.Fatal("renewed unexpired root")
	}
}
