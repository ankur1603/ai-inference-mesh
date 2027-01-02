// Package cluster signs and verifies cluster descriptors and model catalogs.
package cluster

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/inference"
	"strconv"
)

const (
	DescriptorFile   = "cluster.json"
	CatalogFile      = "catalog.json"
	cachedCatalog    = "catalog.cache.json"
	signingKey       = "catalog.key"
	CatalogNamespace = "mlx-catalog"
	maxRecordBytes   = 64 << 10
)

type Descriptor struct {
	Body struct {
		Version int      `json:"version"`
		ID      string   `json:"id"`
		Name    string   `json:"name"`
		Key     []byte   `json:"catalog_key"`
		Seeds   []string `json:"seeds,omitempty"`
	} `json:"cluster"`
	Signature []byte `json:"signature"`
}

type Model struct {
	Alias           string               `json:"alias"`
	Bundle          string               `json:"bundle_sha256"`
	Stages          int                  `json:"stages"`
	ArtifactURL     string               `json:"artifact_url,omitempty"`
	ArtifactHash    string               `json:"artifact_sha256,omitempty"`
	Capability      inference.Capability `json:"capability,omitempty"`
	HubRepo         string               `json:"hub_repo,omitempty"`
	HubRevision     string               `json:"hub_revision,omitempty"`
	HubCuts         string               `json:"hub_cuts,omitempty"`
	HubVersion      int                  `json:"hub_version,omitempty"`
	ArtifactBytes   int64                `json:"artifact_bytes,omitempty"`
	ContextTokens   int                  `json:"full_context_tokens,omitempty"`
	ContextSessions int                  `json:"full_context_sessions,omitempty"`
	ScaleToZero     bool                 `json:"scale_to_zero,omitempty"`
}

// SameAssignment compares the serving inputs. A residency policy update does
// not require restarting an already loaded worker.
func (m Model) SameAssignment(other Model) bool {
	m.ScaleToZero, other.ScaleToZero = false, false
	return m == other
}

type Catalog struct {
	Body struct {
		Version        int             `json:"version"`
		Cluster        string          `json:"cluster"`
		Revision       uint64          `json:"revision"`
		Models         []Model         `json:"models"`
		RoutePlacement *RoutePlacement `json:"route_placement,omitempty"`
	} `json:"catalog"`
	Signature []byte `json:"signature"`
}

func fingerprint(key []byte) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])
}

func signedBytes(domain string, body any) ([]byte, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return append([]byte(domain+"\x00"), encoded...), nil
}

func VerifyDescriptor(raw []byte, expectedID string) (Descriptor, error) {
	var desc Descriptor
	if len(raw) > maxRecordBytes || json.Unmarshal(raw, &desc) != nil ||
		desc.Body.Version != 1 || strings.TrimSpace(desc.Body.Name) == "" ||
		len(desc.Body.Key) != ed25519.PublicKeySize || desc.Body.ID != fingerprint(desc.Body.Key) ||
		desc.Body.ID != expectedID {
		return desc, errors.New("cluster descriptor does not match the trusted cluster ID")
	}
	message, err := signedBytes("mlx-mesh-cluster-v1", desc.Body)
	if err != nil || !ed25519.Verify(desc.Body.Key, message, desc.Signature) {
		return desc, errors.New("invalid cluster descriptor signature")
	}
	return desc, nil
}

func (desc Descriptor) VerifyCatalog(raw []byte) (Catalog, error) {
	var cat Catalog
	if len(raw) > maxRecordBytes || json.Unmarshal(raw, &cat) != nil || cat.Body.Version != 1 ||
		len(desc.Body.Key) != ed25519.PublicKeySize || cat.Body.Cluster != desc.Body.ID || cat.Body.Revision == 0 {
		return cat, errors.New("invalid catalog record or cluster")
	}
	message, err := signedBytes("mlx-mesh-catalog-v1", cat.Body)
	if err != nil || !ed25519.Verify(desc.Body.Key, message, cat.Signature) {
		return cat, errors.New("invalid catalog signature")
	}
	seen := make(map[string]bool)
	for _, model := range cat.Body.Models {
		digest, err := hex.DecodeString(model.Bundle)
		if model.Alias == "" || model.Alias != strings.TrimSpace(model.Alias) || seen[model.Alias] ||
			err != nil || len(digest) != sha256.Size || model.Bundle != strings.ToLower(model.Bundle) {
			return cat, fmt.Errorf("invalid model catalog entry %q", model.Alias)
		}
		if model.ContextTokens != 0 || model.ContextSessions != 0 {
			if model.ContextTokens < 1 || model.ContextTokens > artifact.MaxFitPreviewContext || model.ContextSessions < 1 ||
				model.ContextSessions > artifact.MaxFitPreviewSessions || model.HubRepo == "" || model.HubCuts == "" {
				return cat, fmt.Errorf("invalid full-context workload for %q", model.Alias)
			}
		}
		if model.Capability == inference.WholeText {
			if model.Stages != 1 || model.ArtifactBytes < 4 || model.ArtifactBytes > 1<<40 || model.ArtifactURL != "" || model.ArtifactHash != "" {
				return cat, fmt.Errorf("invalid whole-model artifact entry %q", model.Alias)
			}
		} else if model.ArtifactBytes != 0 {
			return cat, fmt.Errorf("unexpected whole-model artifact size for %q", model.Alias)
		} else if model.Capability != "" {
			if !model.Capability.IsSpeech() || model.Stages != 1 || model.ArtifactURL != "" || model.ArtifactHash != "" {
				return cat, fmt.Errorf("invalid speech catalog entry %q", model.Alias)
			}
		} else if model.Stages < 2 {
			return cat, fmt.Errorf("invalid stage count for model %q", model.Alias)
		}
		if model.HubRepo != "" || model.HubRevision != "" || model.HubVersion != 0 || model.HubCuts != "" {
			if model.Capability != "" || model.Stages > 256 || model.ArtifactURL != "" || model.ArtifactHash != "" ||
				!artifact.ValidHubRepo(model.HubRepo) || !artifact.ValidHubRevision(model.HubRevision) ||
				(model.HubVersion != 0 && model.HubVersion != artifact.HubRangeVersion) {
				return cat, fmt.Errorf("invalid direct Hub source for %q", model.Alias)
			}
			if _, err := model.HubBoundaries(); err != nil {
				return cat, fmt.Errorf("invalid cuts for %q: %w", model.Alias, err)
			}
		}
		if model.ArtifactURL != "" || model.ArtifactHash != "" {
			hash, err := hex.DecodeString(model.ArtifactHash)
			if artifact.ValidateURL(model.ArtifactURL) != nil || err != nil ||
				len(hash) != sha256.Size || model.ArtifactHash != strings.ToLower(model.ArtifactHash) {
				return cat, fmt.Errorf("invalid artifact source for model %q", model.Alias)
			}
		}
		seen[model.Alias] = true
	}
	if cat.Body.RoutePlacement != nil {
		if err := cat.Body.RoutePlacement.validate(cat.Body.Models); err != nil {
			return cat, err
		}
	}
	return cat, nil
}

func (desc Descriptor) CatalogKey() string {
	return "/" + CatalogNamespace + "/" + desc.Body.ID
}

// Validate and Select let Kademlia store only signed catalogs and prefer the newest revision.
func (desc Descriptor) Validate(key string, raw []byte) error {
	if key != desc.CatalogKey() {
		return errors.New("catalog key belongs to another cluster")
	}
	_, err := desc.VerifyCatalog(raw)
	return err
}

func (desc Descriptor) Select(key string, records [][]byte) (int, error) {
	if key != desc.CatalogKey() {
		return -1, errors.New("catalog key belongs to another cluster")
	}
	best := -1
	var revision uint64
	var signature []byte
	for index, record := range records {
		cat, err := desc.VerifyCatalog(record)
		if err != nil {
			continue
		}
		if best < 0 || cat.Body.Revision > revision ||
			(cat.Body.Revision == revision && bytes.Compare(cat.Signature, signature) > 0) {
			best, revision, signature = index, cat.Body.Revision, cat.Signature
		}
	}
	if best < 0 {
		return -1, errors.New("no valid catalog record")
	}
	return best, nil
}

// HubBoundaries parses the signed layer cuts. Older catalogs omit the cuts.
func (m Model) HubBoundaries() ([]int, error) {
	if m.HubCuts == "" {
		return nil, nil
	}
	parts := strings.Split(m.HubCuts, ",")
	if len(parts) != m.Stages-1 || len(parts) > 255 || m.HubVersion != artifact.HubRangeVersion {
		return nil, errors.New("unexpected stage boundary count")
	}
	var cuts []int
	previous := 0
	for _, part := range parts {
		cut, err := strconv.Atoi(part)
		if err != nil || cut <= previous || cut >= 4096 || strconv.Itoa(cut) != part {
			return nil, errors.New("stage boundaries must increase")
		}
		cuts = append(cuts, cut)
		previous = cut
	}
	return cuts, nil
}

// StagedModels exposes only supported serving entries. Keep the full catalog
// for signature verification and compatibility with existing mixed catalogs.
func StagedModels(catalog Catalog) []Model {
	var models []Model
	for _, model := range catalog.Body.Models {
		if model.Capability == "" {
			models = append(models, model)
		}
	}
	return models
}
