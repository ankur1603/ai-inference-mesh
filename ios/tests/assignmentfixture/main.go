// assignmentfixture creates an isolated author and a signed simulator assignment.
package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"ai-inference-mesh/internal/cluster"
)

func run() error {
	if len(os.Args) != 5 {
		return fmt.Errorf("usage: assignmentfixture bundle-manifest stage-manifest serving-directory source-url")
	}
	bundle, manifest, destination, source := os.Args[1], os.Args[2], os.Args[3], os.Args[4]
	dir, err := os.MkdirTemp("", "mesh-ios-author-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	owner := filepath.Join(dir, "owner")
	desc, err := cluster.Create(owner, "iOS fixture", nil)
	if err != nil {
		return err
	}
	const model = "ios-qwen3-fixture"
	if _, err := cluster.AddModel(owner, model, bundle); err != nil {
		return err
	}
	deviceKey, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		return err
	}
	deviceHash := sha256.Sum256(deviceKey)
	device := hex.EncodeToString(deviceHash[:])
	raw, err := os.ReadFile(manifest)
	if err != nil {
		return err
	}
	assignment, err := cluster.IssueMobileStageAssignment(owner, model, device, source, raw, nil, time.Now())
	if err != nil {
		return err
	}
	signed, err := json.Marshal(assignment)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(destination, "stage.assignment.json"), signed, 0600); err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"cluster": desc.Body.ID, "catalog_key": desc.Body.Key, "device": device, "model": model,
	})
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
