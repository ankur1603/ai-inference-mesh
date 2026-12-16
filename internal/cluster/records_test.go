package cluster

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestJoinAndCatalogRevisions(t *testing.T) {
	root := t.TempDir()
	author := filepath.Join(root, "author")
	joined := filepath.Join(root, "joined")
	desc, err := Create(author, "Test Mesh", nil)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(author, DescriptorFile)
	raw, err := readRecord(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyDescriptor(bytes.ReplaceAll(raw, []byte("Test Mesh"), []byte("Other Mesh")), desc.Body.ID); err == nil {
		t.Fatal("accepted a tampered descriptor")
	}
	if _, err := Join(joined, path, "wrong"); err == nil {
		t.Fatal("joined without the correct pinned fingerprint")
	}
	if _, err := Join(joined, path, desc.Body.ID); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(root, "foreign")
	other, err := Create(foreign, "Other Mesh", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Join(joined, filepath.Join(foreign, DescriptorFile), other.Body.ID); err == nil {
		t.Fatal("overwrote a trusted cluster")
	}
	store, err := OpenStore(joined)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := readRecord(filepath.Join(author, CatalogFile))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.apply(initial); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(root, "bundle-manifest.json")
	if err := os.WriteFile(manifest, []byte(`{"format":"safetensors","stage_count":3,"layer_count":12}`), 0600); err != nil {
		t.Fatal(err)
	}
	cat, err := AddModel(author, "qwen", manifest)
	if err != nil || cat.Body.Revision != 2 {
		t.Fatalf("could not add model: revision %d, err %v", cat.Body.Revision, err)
	}
	cat, err = AddModel(author, "qwen", manifest)
	if err != nil || cat.Body.Revision != 2 {
		t.Fatalf("identical update changed revision: %d, err %v", cat.Body.Revision, err)
	}
	latest, err := readRecord(filepath.Join(author, CatalogFile))
	if err != nil {
		t.Fatal(err)
	}
	tampered := bytes.ReplaceAll(latest, []byte("qwen"), []byte("fake"))
	if _, err := store.apply(tampered); err == nil {
		t.Fatal("accepted a catalog with a tampered alias")
	}
	if err := desc.Validate(other.CatalogKey(), latest); err == nil {
		t.Fatal("accepted a catalog under a different cluster key")
	}
	if index, err := desc.Select(desc.CatalogKey(), [][]byte{tampered, initial, latest}); err != nil || index != 2 {
		t.Fatalf("DHT did not select the newest valid catalog: index %d, err %v", index, err)
	}
	if _, err := store.apply(latest); err != nil {
		t.Fatal(err)
	}
	if _, err := store.apply(initial); err == nil {
		t.Fatal("rolled back a newer catalog")
	}
	reopened, err := OpenStore(joined)
	if err != nil {
		t.Fatal(err)
	}
	cat, ok := reopened.Current()
	if !ok || cat.Body.Revision != 2 || len(cat.Body.Models) != 1 || cat.Body.Models[0].Alias != "qwen" {
		t.Fatalf("wrong cached catalog after reopen: %+v", cat.Body)
	}
}
