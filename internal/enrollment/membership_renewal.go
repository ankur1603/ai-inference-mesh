package enrollment

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const membershipRenewalEndpoint = Endpoint + "/renew"
const membershipRenewalWindow = 24 * time.Hour
const membershipProofDomain = "mesh/membership-renewal/v1\x00"

type membershipProof struct {
	Cluster string
	Entry   string
	Issued  int64
	Gateway bool
}

func parseMembershipCertificate(data []byte) *x509.Certificate {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil
	}
	cert, _ := x509.ParseCertificate(block.Bytes)
	return cert
}

func (j *Job) MembershipExpired(now time.Time) bool {
	cert := parseMembershipCertificate(j.Status.Certificate)
	return j.Status.State == Approved && cert != nil && !now.Before(cert.NotAfter)
}

func (j *Job) MembershipRenewalDue(now time.Time) bool {
	cert := parseMembershipCertificate(j.Status.Certificate)
	return j.Status.State == Approved && cert != nil && !now.Add(membershipRenewalWindow).Before(cert.NotAfter)
}

func (j *Job) membershipProof(dir string, gateway bool) (signedRecord[membershipProof], error) {
	var proof signedRecord[membershipProof]
	raw, err := os.ReadFile(filepath.Join(dir, PeerKey))
	if err != nil {
		return proof, err
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return proof, errors.New("invalid enrolled membership key")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	private, ok := key.(ed25519.PrivateKey)
	if err != nil || !ok {
		return proof, errors.New("invalid enrolled membership key")
	}
	proof.Body = membershipProof{Cluster: j.ClusterID, Entry: identity(j.Claim), Issued: time.Now().UnixMilli(), Gateway: gateway}
	body, _ := json.Marshal(proof.Body)
	proof.Signature = ed25519.Sign(private, append([]byte(membershipProofDomain), body...))
	return proof, nil
}

func (j *Job) RenewMembership(ctx context.Context, dir string) ([]byte, error) {
	proof, err := j.membershipProof(dir, false)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(proof)
	if err != nil {
		return nil, err
	}
	client, err := j.enrollmentClient()
	if err != nil {
		return nil, err
	}
	defer client.CloseIdleConnections()
	url := strings.TrimRight(j.Invite.Body.Endpoint, "/") + membershipRenewalEndpoint
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("waiting for the owner to renew Mesh credentials: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Mesh credential renewal returned HTTP %d", res.StatusCode)
	}
	var result struct{ Certificate []byte }
	if err := json.NewDecoder(io.LimitReader(res.Body, 16<<10)).Decode(&result); err != nil {
		return nil, err
	}
	return result.Certificate, nil
}

func (j *Job) SaveRenewedMembership(dir string, data []byte) (bool, error) {
	current, nextCert := parseMembershipCertificate(j.Status.Certificate), parseMembershipCertificate(data)
	if nextCert == nil || current == nil {
		return false, errors.New("invalid renewed Mesh certificate")
	}
	if bytes.Equal(data, j.Status.Certificate) {
		return false, nil
	}
	if !nextCert.NotAfter.After(current.NotAfter) || !bytes.Equal(current.RawSubjectPublicKeyInfo, nextCert.RawSubjectPublicKeyInfo) {
		return false, errors.New("renewed Mesh certificate changed the key or did not extend the validity")
	}
	next := *j
	next.Status.Certificate = data
	if err := next.verifyMembership(dir); err != nil {
		return false, err
	}
	if err := next.save(dir); err != nil {
		return false, err
	}
	*j = next
	return true, nil
}

func (i *Issuer) renewMembership(w http.ResponseWriter, r *http.Request) {
	var proof signedRecord[membershipProof]
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&proof); err != nil {
		http.Error(w, "invalid renewal request", http.StatusBadRequest)
		return
	}
	i.mu.Lock()
	certificate, err := i.renewMembershipLocked(proof, false, "", "")
	i.mu.Unlock()
	if err != nil {
		http.Error(w, "could not save membership renewal", http.StatusInternalServerError)
		return
	}
	if certificate == nil {
		http.Error(w, "membership renewal denied", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(struct{ Certificate []byte }{certificate})
}

// The issuer lock protects both approval checks and certificate replacement.
// Retries within the proof lifetime return the same newly issued certificate.
func (i *Issuer) renewMembershipLocked(proof signedRecord[membershipProof], gateway bool, ticketID, address string) ([]byte, error) {
	b := proof.Body
	now := i.now()
	lifetime := 2 * time.Minute
	if gateway {
		lifetime = 11 * time.Minute
	}
	issued := time.UnixMilli(b.Issued)
	e, ok := i.entries[b.Entry]
	if !ok || e.Status.State != Approved || b.Cluster != i.clusterID || b.Gateway != gateway ||
		issued.After(now.Add(time.Minute)) || !now.Before(issued.Add(lifetime)) ||
		(gateway && (e.TicketID != ticketID || e.Status.IP != address)) {
		return nil, nil
	}
	cert := e.certificate()
	if cert == nil || now.Before(cert.NotBefore) || (!gateway && !now.Before(cert.NotAfter)) {
		return nil, nil
	}
	key, ok := cert.PublicKey.(ed25519.PublicKey)
	raw, _ := json.Marshal(b)
	if !ok || !ed25519.Verify(key, append([]byte(membershipProofDomain), raw...), proof.Signature) {
		return nil, nil
	}
	if gateway && !now.Before(cert.NotAfter) {
		for _, other := range i.entries {
			if other.ID != e.ID && other.Status.State == Approved && other.Status.IP == e.Status.IP {
				if previous := other.certificate(); previous != nil && now.Before(previous.NotAfter) {
					return nil, nil
				}
			}
		}
	}
	if now.Add(membershipRenewalWindow).Before(cert.NotAfter) || !i.authority.cert.NotAfter.After(cert.NotAfter) {
		if !now.Before(cert.NotAfter) {
			return nil, nil
		}
		return e.Status.Certificate, nil
	}
	csr, err := e.Request.validate()
	if err != nil {
		return nil, err
	}
	csrKey, ok := csr.PublicKey.(ed25519.PublicKey)
	if !ok || !bytes.Equal(csrKey, key) {
		return nil, nil
	}
	if err := i.approve(&e, csr); err != nil {
		return nil, err
	}
	if err := i.save(e); err != nil {
		return nil, err
	}
	return e.Status.Certificate, nil
}
