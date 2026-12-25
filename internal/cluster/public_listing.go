package cluster

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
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
	Description string            `json:"description,omitempty"`
	Tags        []string          `json:"tags,omitempty"`
	ModelTags   map[string]string `json:"model_tags,omitempty"`
}

func ReadPublicListingDetails(dir string) (PublicListingDetails, error) {
	var details PublicListingDetails
	raw, err := readRecord(filepath.Join(dir, publicListingDetailsFile))
	if err != nil {
		return details, err
	}
	err = json.Unmarshal(raw, &details)
	return details, err
}

func (listing PublicListing) SaveDetails(dir string) error {
	raw, err := encode(listing.Body.Details)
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
		if len(details.ModelTags) == 0 {
			details.ModelTags = nil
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
		if body.Name != "" || len(body.Models) != 0 || body.Details.Description != "" || len(body.PurposeTags()) != 0 {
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
