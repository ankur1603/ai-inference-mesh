package federation

import (
	"crypto/ed25519"
	"testing"
	"time"

	"ai-inference-mesh/internal/cluster"
)

func TestDescriptorPinIsIndependentOfVPNAuthority(t *testing.T) {
	s := synthetic().Samples["A"]
	var d cluster.Descriptor
	d.Body.Name, d.Body.Version, d.Body.Key, d.Body.ID = "Synthetic A", 1, pub("A"), s.Proof.Binding.Body.Mesh
	d.Signature = ed25519.Sign(key("A"), append([]byte("mlx-mesh-cluster-v1\x00"), encode(d.Body)...))
	if _, err := cluster.VerifyDescriptor(encode(d), s.Proof.Pair.Body.Authority); err == nil {
		t.Fatal("accepted VPN pin as a mesh pin")
	}
	verified, err := cluster.VerifyDescriptor(encode(d), fingerprint(pub("A")))
	if err != nil {
		t.Fatal(err)
	}
	s.Trust.Owner = verified.Body.Key
	if _, err := Permit(encode(s.Proof), s.Trust, time.Unix(start+60, 0)); err != nil {
		t.Fatal(err)
	}
}
