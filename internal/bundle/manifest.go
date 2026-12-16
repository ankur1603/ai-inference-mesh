// Package bundle identifies a staged Safetensors artifact from its manifest.
package bundle

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

type Manifest struct {
	Digest string
	Stages int
}

func Read(path string) (Manifest, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Manifest{}, fmt.Errorf("read bundle manifest: %w", err)
	}
	var data struct {
		Format string `json:"format"`
		Stages int    `json:"stage_count"`
		Layers int    `json:"layer_count"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return Manifest{}, fmt.Errorf("decode bundle manifest: %w", err)
	}
	if (data.Format != "" && data.Format != "safetensors") || data.Stages < 2 || data.Stages > data.Layers {
		return Manifest{}, errors.New("expected a staged Safetensors bundle")
	}
	digest := sha256.Sum256(raw)
	return Manifest{Digest: hex.EncodeToString(digest[:]), Stages: data.Stages}, nil
}
