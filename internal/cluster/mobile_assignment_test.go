package cluster

import (
	"crypto/ed25519"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIssueMobileStageAssignmentRequiresApprovedModel(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "author")
	desc, err := Create(dir, "mobile fixture", nil)
	if err != nil {
		t.Fatal(err)
	}
	bundlePath := filepath.Join(dir, "bundle.json")
	if err := os.WriteFile(bundlePath, []byte(`{"stage_count":3,"layer_count":3}`), 0600); err != nil {
		t.Fatal(err)
	}
	cat, err := AddModel(dir, "fixture", bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("b", 64)
	manifest := []byte(`{"version":1,"name":"stage.gguf","bytes":42,"rank":1,"stages":3,"sha256":"` +
		digest + `","bundle":"` + cat.Body.Models[0].Bundle + `"}`)
	device := strings.Repeat("a", 64)
	source := "https://models.example/stage.gguf"
	now := time.Unix(1_800_000_000, 0)

	signed, err := IssueMobileStageAssignment(dir, "fixture", device, source, manifest, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	message := append([]byte(mobileAssignmentDomain+"\x00"), signed.Payload...)
	if !ed25519.Verify(desc.Body.Key, message, signed.Signature) {
		t.Fatal("assignment does not verify with the cluster catalog key")
	}
	var assignment MobileStageAssignment
	if err := json.Unmarshal(signed.Payload, &assignment); err != nil {
		t.Fatal(err)
	}
	if assignment.Cluster != desc.Body.ID || assignment.Revision != cat.Body.Revision ||
		assignment.Device != device || assignment.Source != source || assignment.Expires != now.Add(mobileAssignmentLifetime).Unix() {
		t.Fatalf("unexpected assignment fields: %+v", assignment)
	}

	raw, err := json.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyMobileStageAssignment(raw, desc, device, now); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyMobileStageAssignment(raw, desc, strings.Repeat("c", 64), now); err == nil {
		t.Fatal("accepted a signed assignment for a different device")
	}
	if _, err := VerifyMobileStageAssignment(raw, desc, device, now.Add(mobileAssignmentLifetime)); err == nil {
		t.Fatal("accepted an expired signed assignment")
	}

	if _, err := IssueMobileStageAssignment(dir, "other-model", device, source, manifest, nil, now); err == nil {
		t.Fatal("issued an assignment for a model absent from the catalog")
	}
	if _, err := IssueMobileStageAssignment(dir, "fixture", device, "https://models.example/other.gguf", manifest, nil, now); err == nil {
		t.Fatal("issued an assignment for a URL that does not match the manifest")
	}
}
