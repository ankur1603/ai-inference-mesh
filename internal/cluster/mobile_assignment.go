package cluster

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"
)

const mobileAssignmentDomain = "mlx-mesh-mobile-stage-v1"
const mobileAssignmentLifetime = 15 * time.Minute

type MobileStageAssignment struct {
	Version  int             `json:"version"`
	Cluster  string          `json:"cluster"`
	Revision uint64          `json:"revision"`
	Device   string          `json:"device"`
	Model    string          `json:"model"`
	Expires  int64           `json:"expires"`
	Source   string          `json:"source"`
	SourceCA []byte          `json:"source_ca,omitempty"`
	Artifact json.RawMessage `json:"artifact"`
}

// SignedMobileStageAssignment carries the exact signed bytes to avoid requiring
// the worker to re-encode the JSON before verification.
type SignedMobileStageAssignment struct {
	Payload   []byte `json:"payload"`
	Signature []byte `json:"signature"`
}

// IssueMobileStageAssignment requires the author key and an approved staged
// model. The caller supplies the authenticated device's fingerprint and the
// stage manifest the owner selected for it.
func IssueMobileStageAssignment(dir, model, device, source string, manifest, sourceCA []byte, now time.Time) (SignedMobileStageAssignment, error) {
	var out SignedMobileStageAssignment
	var stage struct {
		Version int    `json:"version"`
		Name    string `json:"name"`
		Bytes   int64  `json:"bytes"`
		SHA256  string `json:"sha256"`
		Bundle  string `json:"bundle"`
		Rank    int    `json:"rank"`
		Stages  int    `json:"stages"`
	}
	if len(manifest) > 16<<10 || json.Unmarshal(manifest, &stage) != nil ||
		stage.Version != 1 || stage.Bytes < 1 || stage.Stages < 3 || stage.Rank < 1 || stage.Rank >= stage.Stages-1 ||
		!validMobileDigest(device) || !validMobileDigest(stage.SHA256) {
		return out, errors.New("invalid mobile stage manifest or device fingerprint")
	}
	u, err := url.Parse(source)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Opaque != "" || u.Fragment != "" || u.RawQuery != "" ||
		(u.Scheme != "https" && !(u.Scheme == "http" && u.Hostname() == "127.0.0.1")) ||
		stage.Name != path.Base(u.Path) || !strings.HasSuffix(stage.Name, ".gguf") {
		return out, errors.New("invalid mobile stage artifact URL")
	}
	if !validMobileSourceCA(source, sourceCA) {
		return out, errors.New("mobile stage source CA must be a DER CA certificate for an HTTPS source")
	}
	desc, err := ReadDescriptor(dir)
	if err != nil {
		return out, err
	}
	catalog, err := ReadCatalog(dir, desc)
	if err != nil {
		return out, err
	}
	if !slices.ContainsFunc(catalog.Body.Models, func(entry Model) bool {
		return entry.Alias == model && entry.Bundle == stage.Bundle && entry.Stages == stage.Stages && entry.Capability == ""
	}) {
		return out, errors.New("mobile stage does not match an approved catalog model")
	}
	key, err := loadSigningKey(dir, desc)
	if err != nil {
		return out, err
	}
	payload, err := json.Marshal(MobileStageAssignment{
		Version: 1, Cluster: desc.Body.ID, Revision: catalog.Body.Revision, Device: device, Model: model,
		Expires: now.Add(mobileAssignmentLifetime).Unix(), Source: source, SourceCA: sourceCA, Artifact: manifest,
	})
	if err != nil {
		return out, err
	}
	return SignedMobileStageAssignment{
		Payload:   payload,
		Signature: ed25519.Sign(key, append([]byte(mobileAssignmentDomain+"\x00"), payload...)),
	}, nil
}

func validMobileSourceCA(source string, der []byte) bool {
	if len(der) == 0 {
		return true
	}
	if len(der) > 4<<10 || !strings.HasPrefix(source, "https://") {
		return false
	}
	cert, err := x509.ParseCertificate(der)
	return err == nil && cert.IsCA && cert.KeyUsage&x509.KeyUsageCertSign != 0
}

func validMobileDigest(value string) bool {
	raw, err := hex.DecodeString(value)
	return err == nil && len(raw) == 32 && value == strings.ToLower(value)
}

// VerifyMobileStageAssignment checks an assignment against the enrolled
// cluster and local device before that device opens a worker listener.
func VerifyMobileStageAssignment(raw []byte, desc Descriptor, device string, now time.Time) (MobileStageAssignment, error) {
	var assignment MobileStageAssignment
	var signed SignedMobileStageAssignment
	if len(raw) > 32<<10 || json.Unmarshal(raw, &signed) != nil ||
		len(desc.Body.Key) != ed25519.PublicKeySize ||
		!ed25519.Verify(desc.Body.Key, append([]byte(mobileAssignmentDomain+"\x00"), signed.Payload...), signed.Signature) {
		return assignment, errors.New("invalid mobile assignment signature")
	}
	if json.Unmarshal(signed.Payload, &assignment) != nil || assignment.Version != 1 ||
		assignment.Cluster != desc.Body.ID || assignment.Device != device ||
		assignment.Model == "" || assignment.Revision == 0 ||
		!time.Unix(assignment.Expires, 0).After(now) ||
		time.Unix(assignment.Expires, 0).After(now.Add(mobileAssignmentLifetime+time.Minute)) {
		return assignment, errors.New("mobile assignment is expired or belongs to a different device or cluster")
	}
	if !validMobileSourceCA(assignment.Source, assignment.SourceCA) {
		return assignment, errors.New("invalid signed mobile stage source CA")
	}
	return assignment, nil
}
