package enrollment

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMembershipRenewalChecksApprovalAndDeviceKey(t *testing.T) {
	root, caKey, err := CreateAuthority("test")
	if err != nil {
		t.Fatal(err)
	}
	ca, err := NewAuthority(root, caKey)
	if err != nil {
		t.Fatal(err)
	}
	pub, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, private)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	rawKey, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, PeerKey), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: rawKey}), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	j := Job{Claim: "known test claim", ClusterID: "original mesh"}
	id := identity(j.Claim)
	issuer := Issuer{now: func() time.Time { return now }, authority: ca, clusterID: j.ClusterID, entries: make(map[string]Entry), path: filepath.Join(dir, "entries.json")}
	entry := Entry{ID: id, TicketID: "bound ticket", Request: Request{Name: "worker", DiskMiB: 2048, WeightsMiB: 1024, CSR: csr},
		Status: Status{State: Approved, IP: "10.77.0.11"}}
	makeCertificate := func(expiry time.Time) []byte {
		t.Helper()
		leaf := x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now.Add(-48 * time.Hour), NotAfter: expiry,
			IPAddresses: nil, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
		der, err := x509.CreateCertificate(rand.Reader, &leaf, ca.cert, pub, ca.key)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	}
	entry.Status.Certificate = makeCertificate(now.Add(2 * time.Hour))
	j.Status = entry.Status
	j.Invite.Body.CA = root
	issuer.entries[id] = entry
	direct, err := j.membershipProof(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if !j.MembershipRenewalDue(now) {
		t.Fatal("renewal is due")
	}
	newCert, err := issuer.renewMembershipLocked(direct, false, "", "")
	if err != nil || len(newCert) == 0 || bytes.Equal(newCert, entry.Status.Certificate) {
		t.Fatalf("direct renewal: %v", err)
	}
	if saved, err := j.SaveRenewedMembership(dir, newCert); err != nil || !saved {
		t.Fatalf("install renewed membership: changed=%t: %v", saved, err)
	}
	retried, err := issuer.renewMembershipLocked(direct, false, "", "")
	if err != nil || !bytes.Equal(retried, newCert) {
		t.Fatal("retry reissued the certificate")
	}

	entry.Status.Certificate = makeCertificate(now.Add(-time.Hour))
	issuer.entries[id] = entry
	gateway, err := j.membershipProof(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		proof   signedRecord[membershipProof]
		gateway bool
		ticket  string
	}{
		{"expired direct certificate", direct, false, ""},
		{"cross-transport replay", direct, true, entry.TicketID},
		{"other reservation", gateway, true, "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cert, err := issuer.renewMembershipLocked(tc.proof, tc.gateway, tc.ticket, entry.Status.IP)
			if err != nil || cert != nil {
				t.Fatalf("invalid proof accepted: %v", err)
			}
		})
	}
	stale := gateway
	stale.Body.Issued = now.Add(-12 * time.Minute).UnixMilli()
	body, _ := json.Marshal(stale.Body)
	stale.Signature = ed25519.Sign(private, append([]byte(membershipProofDomain), body...))
	if cert, err := issuer.renewMembershipLocked(stale, true, entry.TicketID, entry.Status.IP); cert != nil || err != nil {
		t.Fatal("stale proof accepted")
	}
	forged := gateway
	forged.Signature = make([]byte, ed25519.SignatureSize)
	if cert, err := issuer.renewMembershipLocked(forged, true, entry.TicketID, entry.Status.IP); cert != nil || err != nil {
		t.Fatal("forged proof accepted")
	}
	recovered, err := issuer.renewMembershipLocked(gateway, true, entry.TicketID, entry.Status.IP)
	if err != nil || len(recovered) == 0 {
		t.Fatalf("expired credential recovery: %v", err)
	}
	entry.Status.State = Rejected
	issuer.entries[id] = entry
	if cert, err := issuer.renewMembershipLocked(gateway, true, entry.TicketID, entry.Status.IP); cert != nil || err != nil {
		t.Fatal("rejected member recovered")
	}
}
