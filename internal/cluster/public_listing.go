package cluster

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const PublicListingLifetime = 24 * time.Hour

const publicListingDetailsFile = "public-listing-details.json"

func PublicPurposeTags() []string {
	return []string{
		"Accessibility", "Coding", "Data analysis", "Document Q&A", "General chat",
		"Research", "Speech", "Summarization", "Translation", "Writing",
	}
}

func ValidPublicPurpose(tag string) bool {
	return slices.Contains(PublicPurposeTags(), tag)
}

type PublicListingDetails struct {
	Description    string                   `json:"description,omitempty"`
	Tags           []string                 `json:"tags,omitempty"`
	ModelTags      map[string]string        `json:"model_tags,omitempty"`
	InviteRequests string                   `json:"invite_requests,omitempty"`
	MinimumWorker  PublicWorkerRequirements `json:"minimum_worker,omitzero"`
}

// PublicWorkerRequirements are the owner's published minimums for prospective workers.
type PublicWorkerRequirements struct {
	Runtime    string `json:"runtime,omitempty"`
	WeightsMiB int64  `json:"weights_mib,omitempty"`
	DiskMiB    int64  `json:"disk_mib,omitempty"`
	CPUThreads int64  `json:"cpu_threads,omitempty"`
}

// PublicListingSettings is local owner state. The embedded fields keep previously
// saved descriptions and tags readable without automatically opting them in.
type PublicListingSettings struct {
	PublicListingDetails
	DirectoryJoin   bool      `json:"directory_join,omitempty"`
	JoinPolicyLive  bool      `json:"join_policy_live,omitempty"`
	PublicJoinLimit int       `json:"public_join_limit,omitempty"`
	PublicJoinPool  string    `json:"public_join_pool,omitempty"`
	Enabled         bool      `json:"enabled,omitempty"`
	WithdrawPending bool      `json:"withdraw_pending,omitempty"`
	RenewedAt       time.Time `json:"renewed_at,omitzero"`
}

func ReadPublicListingSettings(dir string) (PublicListingSettings, error) {
	var settings PublicListingSettings
	raw, err := readRecord(filepath.Join(dir, publicListingDetailsFile))
	if errors.Is(err, os.ErrNotExist) {
		return settings, nil
	}
	if err != nil {
		return settings, err
	}
	err = json.Unmarshal(raw, &settings)
	return settings, err
}

func WritePublicListingSettings(dir string, settings PublicListingSettings) error {
	raw, err := encode(settings)
	if err != nil {
		return err
	}
	return writeFile(filepath.Join(dir, publicListingDetailsFile), raw)
}

func (body PublicListingBody) PurposeTags() []string {
	tags := slices.Clone(body.Details.Tags)
	for _, tag := range body.Details.ModelTags {
		tags = append(tags, tag)
	}
	slices.Sort(tags)
	return slices.Compact(tags)
}

type PublicListingBody struct {
	Version   int                  `json:"version"`
	ClusterID string               `json:"cluster_id"`
	Key       []byte               `json:"catalog_key"`
	Name      string               `json:"name,omitempty"`
	Models    []string             `json:"models,omitempty"`
	IssuedAt  time.Time            `json:"issued_at"`
	ExpiresAt time.Time            `json:"expires_at"`
	Withdrawn bool                 `json:"withdrawn,omitempty"`
	Details   PublicListingDetails `json:"details,omitzero"`
}

type PublicListing struct {
	Body      PublicListingBody `json:"listing"`
	Signature []byte            `json:"signature"`
}

// SignPublicListing signs the public fields using the local catalog key.
func SignPublicListing(dir string, now time.Time, withdraw bool, details PublicListingDetails) (PublicListing, error) {
	desc, err := ReadDescriptor(dir)
	if err != nil {
		return PublicListing{}, err
	}
	key, err := loadSigningKey(dir, desc)
	if err != nil {
		return PublicListing{}, err
	}
	body := PublicListingBody{
		Version: 1, ClusterID: desc.Body.ID, Key: desc.Body.Key,
		IssuedAt: now.UTC(), ExpiresAt: now.UTC().Add(PublicListingLifetime), Withdrawn: withdraw,
	}
	if !withdraw {
		catalog, err := ReadCatalog(dir, desc)
		if err != nil {
			return PublicListing{}, err
		}
		body.Name = strings.TrimSpace(desc.Body.Name)
		for _, model := range catalog.Body.Models {
			body.Models = append(body.Models, model.Alias)
		}
		slices.Sort(body.Models)
		details.Description = strings.TrimSpace(details.Description)
		details.Tags = slices.Clone(details.Tags)
		slices.Sort(details.Tags)
		details.Tags = slices.Compact(details.Tags)
		if len(details.Tags) == 0 {
			details.Tags = nil
		}
		// Catalog changes can remove an alias while its purpose is still in local settings.
		modelTags := make(map[string]string)
		for _, alias := range body.Models {
			if tag, ok := details.ModelTags[alias]; ok {
				modelTags[alias] = tag
			}
		}
		details.ModelTags = nil
		if len(modelTags) != 0 {
			details.ModelTags = modelTags
		}
		body.Details = details
	}
	message, err := signedBytes("mlx-mesh-public-listing-v1", body)
	if err != nil {
		return PublicListing{}, err
	}
	listing := PublicListing{Body: body, Signature: ed25519.Sign(key, message)}
	return listing, listing.Verify(now)
}

func (listing PublicListing) Verify(now time.Time) error {
	body := listing.Body
	if body.Version != 1 || len(body.Key) != ed25519.PublicKeySize || body.ClusterID != fingerprint(body.Key) ||
		body.IssuedAt.IsZero() || body.IssuedAt.After(now.Add(time.Minute)) || !body.ExpiresAt.After(now) ||
		!body.ExpiresAt.After(body.IssuedAt) || body.ExpiresAt.Sub(body.IssuedAt) > PublicListingLifetime {
		return errors.New("invalid or expired public mesh listing")
	}
	if body.Withdrawn {
		if body.Name != "" || len(body.Models) != 0 || body.Details.Description != "" || len(body.PurposeTags()) != 0 ||
			body.Details.InviteRequests != "" || body.Details.MinimumWorker != (PublicWorkerRequirements{}) {
			return errors.New("invalid public mesh withdrawal")
		}
	} else {
		if !validListingText(body.Name, 160) || len(body.Models) > 64 || !slices.IsSorted(body.Models) {
			return errors.New("public mesh listings support a name and up to 64 model aliases, each up to 160 bytes")
		}
		for i, alias := range body.Models {
			if !validListingText(alias, 160) || (i > 0 && alias == body.Models[i-1]) {
				return errors.New("invalid public mesh model alias")
			}
		}
		if err := body.validateDetails(); err != nil {
			return err
		}
	}
	message, err := signedBytes("mlx-mesh-public-listing-v1", body)
	if err != nil || !ed25519.Verify(body.Key, message, listing.Signature) {
		return errors.New("invalid public mesh listing signature")
	}
	return nil
}

func (body PublicListingBody) validateDetails() error {
	details := body.Details
	if details.InviteRequests != "" && details.InviteRequests != "accepting" && details.InviteRequests != "paused" {
		return errors.New("invalid invite request status")
	}
	worker := details.MinimumWorker
	if worker.Runtime != "" && worker.Runtime != "mlx" && worker.Runtime != "llama.cpp" {
		return errors.New("invalid minimum worker runtime")
	}
	if worker.WeightsMiB < 0 || worker.WeightsMiB > 1<<20 || worker.DiskMiB < 0 || worker.DiskMiB > 1<<20 ||
		worker.CPUThreads < 0 || worker.CPUThreads > 1<<16 {
		return errors.New("invalid minimum worker resources")
	}
	if details.Description != "" && !validListingText(details.Description, 300) {
		return errors.New("use a short description of up to 300 bytes on one line")
	}
	if len(details.Tags) > len(PublicPurposeTags()) || !slices.IsSorted(details.Tags) {
		return errors.New("invalid mesh purpose tags")
	}
	for i, tag := range details.Tags {
		if !ValidPublicPurpose(tag) || (i > 0 && tag == details.Tags[i-1]) {
			return errors.New("invalid mesh purpose tag")
		}
	}
	for model, tag := range details.ModelTags {
		if !slices.Contains(body.Models, model) || !ValidPublicPurpose(tag) {
			return errors.New("model purpose must use a supported tag and a current catalog alias")
		}
	}
	return nil
}

func validListingText(s string, limit int) bool {
	return s != "" && len(s) <= limit && utf8.ValidString(s) &&
		strings.TrimSpace(s) == s && strings.IndexFunc(s, unicode.IsControl) < 0
}
