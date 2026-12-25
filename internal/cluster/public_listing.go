package cluster

import (
	"crypto/ed25519"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const PublicListingLifetime = 24 * time.Hour

type PublicListingBody struct {
	Version   int       `json:"version"`
	ClusterID string    `json:"cluster_id"`
	Key       []byte    `json:"catalog_key"`
	Name      string    `json:"name,omitempty"`
	Models    []string  `json:"models,omitempty"`
	IssuedAt  time.Time `json:"issued_at"`
	ExpiresAt time.Time `json:"expires_at"`
	Withdrawn bool      `json:"withdrawn,omitempty"`
}

type PublicListing struct {
	Body      PublicListingBody `json:"listing"`
	Signature []byte            `json:"signature"`
}

// SignPublicListing discloses only the name and model aliases from owner state.
func SignPublicListing(dir string, now time.Time, withdraw bool) (PublicListing, error) {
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
		if body.Name != "" || len(body.Models) != 0 {
			return errors.New("invalid public mesh withdrawal")
		}
	} else {
		if !validListingText(body.Name) || len(body.Models) > 64 || !slices.IsSorted(body.Models) {
			return errors.New("public mesh listings support a name and up to 64 model aliases, each up to 160 bytes")
		}
		for i, alias := range body.Models {
			if !validListingText(alias) || (i > 0 && alias == body.Models[i-1]) {
				return errors.New("invalid public mesh model alias")
			}
		}
	}
	message, err := signedBytes("mlx-mesh-public-listing-v1", body)
	if err != nil || !ed25519.Verify(body.Key, message, listing.Signature) {
		return errors.New("invalid public mesh listing signature")
	}
	return nil
}

func validListingText(s string) bool {
	return s != "" && len(s) <= 160 && utf8.ValidString(s) &&
		strings.TrimSpace(s) == s && strings.IndexFunc(s, unicode.IsControl) < 0
}
