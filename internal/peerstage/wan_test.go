package peerstage

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"net/url"
	"testing"

	libcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
)

func TestWANMembershipRequiresExpectedClusterAndPeer(t *testing.T) {
	creds := testQUICCredentials(t)
	creds.clusterID = "cluster-one"
	root, err := x509.ParseCertificate(creds.config.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	issue := func(id string) ([]byte, peer.ID) {
		t.Helper()
		public, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		leaf := *root
		leaf.IsCA, leaf.KeyUsage = false, x509.KeyUsageDigitalSignature
		leaf.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		leaf.URIs = []*url.URL{{Scheme: "urn", Opaque: "mlx-mesh:cluster:" + id}}
		raw, err := x509.CreateCertificate(rand.Reader, &leaf, root, public, creds.config.Certificates[0].PrivateKey)
		if err != nil {
			t.Fatal(err)
		}
		libKey, err := libcrypto.UnmarshalEd25519PublicKey(public)
		if err != nil {
			t.Fatal(err)
		}
		peerID, err := peer.IDFromPublicKey(libKey)
		if err != nil {
			t.Fatal(err)
		}
		return raw, peerID
	}
	raw, expected := issue("cluster-one")
	otherCluster, otherPeer := issue("cluster-two")
	if err := creds.verifyMembership(raw, expected, x509.ExtKeyUsageClientAuth); err != nil {
		t.Fatal(err)
	}
	if err := creds.verifyMembership(raw, otherPeer, x509.ExtKeyUsageClientAuth); err == nil {
		t.Fatal("a certificate was accepted for a different authenticated peer")
	}
	if err := creds.verifyMembership(otherCluster, otherPeer, x509.ExtKeyUsageClientAuth); err == nil {
		t.Fatal("a certificate for another cluster was accepted")
	}
	if err := creds.verifyMembership(raw, expected, x509.ExtKeyUsageServerAuth); err == nil {
		t.Fatal("a client-only certificate was accepted as a serving peer")
	}
}
