package cluster

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/bundle"
	"ai-inference-mesh/internal/filelock"
	"ai-inference-mesh/internal/inference"
	"ai-inference-mesh/internal/placement"
)

func readRecord(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, maxRecordBytes+1))
}

func lockState(dir string) (*os.File, error) {
	lock, err := os.OpenFile(filepath.Join(dir, ".cluster.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := filelock.Acquire(context.Background(), lock); err != nil {
		lock.Close()
		return nil, err
	}
	return lock, nil
}

func writeFile(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".cluster-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func encode(record any) ([]byte, error) {
	raw, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return nil, err
	}
	if len(raw)+1 > maxRecordBytes {
		return nil, errors.New("cluster record exceeds 64 KiB")
	}
	return append(raw, '\n'), nil
}

func Create(dir, name string, seeds []string) (Descriptor, error) {
	var desc Descriptor
	if strings.TrimSpace(name) == "" {
		return desc, errors.New("cluster name is required")
	}
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		return desc, err
	}
	desc.Body.Version, desc.Body.ID, desc.Body.Name = 1, fingerprint(public), strings.TrimSpace(name)
	desc.Body.Key, desc.Body.Seeds = public, seeds
	message, err := signedBytes("mlx-mesh-cluster-v1", desc.Body)
	if err != nil {
		return desc, err
	}
	desc.Signature = ed25519.Sign(private, message)
	raw, err := encode(desc)
	if err != nil {
		return desc, err
	}
	var cat Catalog
	cat.Body.Version, cat.Body.Cluster, cat.Body.Revision = 1, desc.Body.ID, 1
	cat.Body.Models = []Model{}
	if err := os.Mkdir(dir, 0700); err != nil {
		return desc, fmt.Errorf("create new cluster directory: %w", err)
	}
	if err := writeFile(filepath.Join(dir, signingKey), private.Seed()); err != nil {
		return desc, err
	}
	if err := writeCatalog(dir, desc, cat, private); err != nil {
		return desc, err
	}
	return desc, writeFile(filepath.Join(dir, DescriptorFile), raw)
}

func Join(dir, descriptorPath, expectedID string) (Descriptor, error) {
	return JoinNamed(dir, descriptorPath, expectedID, "")
}

func JoinNamed(dir, descriptorPath, expectedID, nodeName string) (Descriptor, error) {
	raw, err := readRecord(descriptorPath)
	if err != nil {
		return Descriptor{}, err
	}
	return JoinRecord(dir, raw, expectedID, nodeName)
}

// JoinRecord verifies an imported descriptor and saves the local node profile.
func JoinRecord(dir string, raw []byte, expectedID, nodeName string) (Descriptor, error) {
	if strings.TrimSpace(nodeName) != "" {
		if _, err := normalizeName(nodeName); err != nil {
			return Descriptor{}, err
		}
	}
	desc, err := VerifyDescriptor(raw, expectedID)
	if err != nil {
		return desc, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return desc, err
	}
	lock, err := lockState(dir)
	if err != nil {
		return desc, err
	}
	defer lock.Close()
	path := filepath.Join(dir, DescriptorFile)
	previous, err := readRecord(path)
	if err == nil {
		if _, err := VerifyDescriptor(previous, expectedID); err != nil {
			return desc, errors.New("state directory already belongs to a different cluster")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return desc, err
	}
	if err := saveProfile(dir, nodeName); err != nil {
		return desc, err
	}
	return desc, writeFile(path, raw)
}

// ReadDescriptor loads an already trusted local descriptor and rechecks its signature.
func ReadDescriptor(dir string) (Descriptor, error) {
	raw, err := readRecord(filepath.Join(dir, DescriptorFile))
	if err != nil {
		return Descriptor{}, err
	}
	var desc Descriptor
	if err := json.Unmarshal(raw, &desc); err != nil {
		return desc, err
	}
	return VerifyDescriptor(raw, desc.Body.ID)
}

func AddModel(dir, alias, manifestPath string) (Catalog, error) {
	manifest, err := bundle.Read(manifestPath)
	if err != nil {
		return Catalog{}, err
	}
	return addModel(dir, Model{Alias: alias, Bundle: manifest.Digest, Stages: manifest.Stages})
}

func AddWholeText(dir, alias, path string) (Catalog, error) {
	digest, size, err := artifact.InspectGGUF(path)
	if err != nil {
		return Catalog{}, err
	}
	return addModel(dir, Model{Alias: alias, Bundle: digest, Stages: 1,
		Capability: inference.WholeText, ArtifactBytes: size})
}

func AddRemoteModel(ctx context.Context, dir, alias, indexURL string) (Catalog, error) {
	index, hash, err := artifact.FetchIndex(ctx, indexURL)
	if err != nil {
		return Catalog{}, err
	}
	return addModel(dir, Model{
		Alias: alias, Bundle: index.Bundle.Hash, Stages: len(index.Stages), ArtifactURL: indexURL, ArtifactHash: hash,
	})
}

func AddHubModel(ctx context.Context, dir, alias, repo, revision string, stages int) (Catalog, error) {
	plan, err := artifact.PlanHub(ctx, repo, revision, stages)
	if err != nil {
		return Catalog{}, err
	}
	_, digest, err := plan.Bundle()
	if err != nil {
		return Catalog{}, err
	}
	return addModel(dir, Model{Alias: alias, Bundle: digest, Stages: stages, HubRepo: plan.Repo, HubRevision: plan.Revision, HubVersion: plan.Version})
}

func AddAutoHubModel(ctx context.Context, dir, alias, repo, revision string, offers []placement.Offer) (Catalog, error) {
	plan, cuts, err := artifact.AutoHub(ctx, repo, revision, offers)
	if err != nil {
		return Catalog{}, err
	}
	_, digest, err := plan.Bundle()
	if err != nil {
		return Catalog{}, err
	}
	boundaries := make([]string, len(cuts))
	for i, cut := range cuts {
		boundaries[i] = strconv.Itoa(cut)
	}
	return addModel(dir, Model{Alias: alias, Bundle: digest, Stages: len(plan.Stages),
		HubRepo: plan.Repo, HubRevision: plan.Revision, HubVersion: plan.Version, HubCuts: strings.Join(boundaries, ",")})
}

// PublishFullContextModel commits a compatible, already placed checkpoint.
func PublishFullContextModel(dir, alias string, fit artifact.FullContextFit) (Catalog, error) {
	if len(fit.Route) < 2 || len(fit.Cuts) != len(fit.Route)-1 {
		return Catalog{}, errors.New("cannot publish a model without a complete route")
	}
	plan := fit.Plan
	if plan.FullContext != fit.Model.Context || plan.FullContextSessions != fit.Sessions {
		return Catalog{}, errors.New("bundle does not match the full-context workload")
	}
	_, digest, err := plan.Bundle()
	if err != nil {
		return Catalog{}, err
	}
	boundaries := make([]string, len(fit.Cuts))
	for i, cut := range fit.Cuts {
		boundaries[i] = strconv.Itoa(cut)
	}
	return addModel(dir, Model{Alias: alias, Bundle: digest, Stages: len(plan.Stages),
		HubRepo: plan.Repo, HubRevision: plan.Revision, HubVersion: plan.Version, HubCuts: strings.Join(boundaries, ","),
		ContextTokens: fit.Model.Context, ContextSessions: fit.Sessions})
}

func AddSpeechModel(dir, alias, checkpoint string, capability inference.Capability) (Catalog, error) {
	digest, err := inference.SpeechModelDigest(checkpoint, capability)
	if err != nil {
		return Catalog{}, err
	}
	return addModel(dir, Model{Alias: alias, Bundle: digest, Stages: 1, Capability: capability})
}

func addModel(dir string, model Model) (Catalog, error) {
	return updateModels(dir, func(models *[]Model) bool {
		index := slices.IndexFunc(*models, func(existing Model) bool { return existing.Alias == model.Alias })
		if index >= 0 {
			if model.Capability == "" {
				model.ScaleToZero = (*models)[index].ScaleToZero
			}
			if (*models)[index] == model {
				return false
			}
			(*models)[index] = model
		} else {
			*models = append(*models, model)
		}
		return true
	})
}

// SetScaleToZero updates idle residency without changing a model's assignment.
func SetScaleToZero(dir, alias string, enabled bool) (Catalog, error) {
	found := false
	catalog, err := updateModels(dir, func(models *[]Model) bool {
		for i := range *models {
			if (*models)[i].Alias == alias && (*models)[i].Capability == "" {
				found = true
				if (*models)[i].ScaleToZero == enabled {
					return false
				}
				(*models)[i].ScaleToZero = enabled
				return true
			}
		}
		return false
	})
	if err == nil && !found {
		return catalog, errors.New("staged model is not in the catalog")
	}
	return catalog, err
}

// RemoveModel withdraws the model alias from the signed catalog.
func RemoveModel(dir, alias string) (Catalog, error) {
	alias = strings.TrimSpace(alias)
	if alias == "" {
		return Catalog{}, errors.New("model ID is required")
	}
	return updateModels(dir, func(models *[]Model) bool {
		index := slices.IndexFunc(*models, func(existing Model) bool { return existing.Alias == alias })
		if index < 0 {
			return false
		}
		*models = slices.Delete(*models, index, index+1)
		return true
	})
}

func updateModels(dir string, update func(*[]Model) bool) (Catalog, error) {
	desc, err := ReadDescriptor(dir)
	if err != nil {
		return Catalog{}, err
	}
	private, err := loadSigningKey(dir, desc)
	if err != nil {
		return Catalog{}, err
	}
	lock, err := lockState(dir)
	if err != nil {
		return Catalog{}, err
	}
	defer lock.Close()
	cat, err := ReadCatalog(dir, desc)
	if err != nil {
		return cat, err
	}
	if !update(&cat.Body.Models) {
		return cat, nil
	}
	if round := cat.Body.RoutePlacement; round != nil && round.validate(cat.Body.Models) != nil {
		cat.Body.RoutePlacement = &RoutePlacement{}
	}
	cat.Body.Revision++
	err = writeCatalog(dir, desc, cat, private)
	return cat, err
}

func RequireAuthor(dir string, desc Descriptor) error {
	if _, err := loadSigningKey(dir, desc); err != nil {
		return err
	}
	_, err := ReadCatalog(dir, desc)
	return err
}

func ReadCatalog(dir string, desc Descriptor) (Catalog, error) {
	raw, err := readRecord(filepath.Join(dir, CatalogFile))
	if err != nil {
		return Catalog{}, err
	}
	return desc.VerifyCatalog(raw)
}

func loadSigningKey(dir string, desc Descriptor) (ed25519.PrivateKey, error) {
	file, err := os.Open(filepath.Join(dir, signingKey))
	if err != nil {
		return nil, fmt.Errorf("open cluster signing key: %w", err)
	}
	defer file.Close()
	seed, err := io.ReadAll(io.LimitReader(file, ed25519.SeedSize+1))
	if err != nil {
		return nil, err
	}
	if len(seed) != ed25519.SeedSize {
		return nil, errors.New("invalid signing key")
	}
	private := ed25519.NewKeyFromSeed(seed)
	if !private.Public().(ed25519.PublicKey).Equal(ed25519.PublicKey(desc.Body.Key)) {
		return nil, errors.New("signing key does not match the cluster descriptor")
	}
	return private, nil
}

func writeCatalog(dir string, desc Descriptor, cat Catalog, private ed25519.PrivateKey) error {
	message, err := signedBytes("mlx-mesh-catalog-v1", cat.Body)
	if err != nil {
		return err
	}
	cat.Signature = ed25519.Sign(private, message)
	raw, err := encode(cat)
	if err != nil {
		return err
	}
	if _, err := desc.VerifyCatalog(raw); err != nil {
		return err
	}
	return writeFile(filepath.Join(dir, CatalogFile), raw)
}
