package artifact

import (
	"context"
	"net/http"
	"net/netip"
	"net/url"
	"testing"
)

func TestArtifactOriginPolicy(t *testing.T) {
	t.Setenv("MESH_ARTIFACT_ORIGINS", "https://approved.example,http://127.0.0.1:9099")
	t.Setenv("MESH_ARTIFACT_PRIVATE_ORIGINS", "")
	for _, raw := range []string{"https://unapproved.example/model", "http://127.0.0.1:9098/model"} {
		if _, err := artifactRequest(context.Background(), raw); err == nil {
			t.Errorf("accepted an origin outside local policy: %s", raw)
		}
	}
	req, err := artifactRequest(context.Background(), "https://approved.example/model")
	if err != nil {
		t.Fatal(err)
	}
	other, _ := url.Parse("https://other.example/model")
	redirect := req.Clone(req.Context())
	redirect.URL = other
	if err := checkArtifactRedirect(redirect, []*http.Request{req}); err == nil {
		t.Fatal("accepted a redirect to a different origin")
	}
	policy := req.Context().Value(originPolicyKey{}).(originPolicy)
	for _, address := range []string{"127.0.0.1", "192.168.0.9", "169.254.0.1", "100.64.0.1", "::ffff:127.0.0.1"} {
		if allowedArtifactIP(netip.MustParseAddr(address), policy) {
			t.Errorf("accepted a non-public address for a public origin: %s", address)
		}
	}
}
