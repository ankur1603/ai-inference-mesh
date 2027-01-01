package enrollment

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/filelock"
)

type MobileStatus struct {
	Cluster       string `json:"cluster"`
	ClusterName   string `json:"cluster_name"`
	CatalogKey    []byte `json:"catalog_key"`
	Device        string `json:"device"`
	State         string `json:"state"`
	RequesterOnly bool   `json:"requester_only,omitempty"`
}

// PreviewRequesterInvite verifies a join link before the user confirms enrollment.
func PreviewRequesterInvite(raw []byte, clusterID string) (MobileStatus, error) {
	invite, desc, err := cluster.ParseInvite(raw, clusterID, time.Now())
	if err != nil {
		return MobileStatus{}, err
	}
	if !invite.Body.RequesterOnly || invite.Body.WireGuard {
		return MobileStatus{}, errors.New("the link must contain a LAN requester invitation")
	}
	return MobileStatus{Cluster: desc.Body.ID, ClusterName: desc.Body.Name, RequesterOnly: true}, nil
}

// BeginMobile creates one LAN enrollment using the same invite checks and
// persistent private identity as the desktop worker.
func BeginMobile(ctx context.Context, dir string, invite []byte, clusterID, deviceName string) (MobileStatus, error) {
	return beginMobile(ctx, dir, invite, clusterID, deviceName, mobilePlatform())
}

func mobilePlatform() string {
	if runtime.GOOS == "android" {
		return "android/" + runtime.GOARCH
	}
	return "ios/arm64"
}

func beginMobile(ctx context.Context, dir string, invite []byte, clusterID, deviceName, platform string) (MobileStatus, error) {
	if platform != "ios/arm64" && platform != "android/arm64" {
		return MobileStatus{}, errors.New("unsupported mobile platform")
	}
	lock, err := lockMobileEnrollment(ctx, dir)
	if err != nil {
		return MobileStatus{}, err
	}
	defer lock.Close()

	if _, err := ReadJob(dir); err == nil {
		return MobileStatus{}, errors.New("this device already has a Mesh enrollment")
	} else if !errors.Is(err, os.ErrNotExist) {
		return MobileStatus{}, err
	}
	trusted, _, err := cluster.ParseInvite(invite, strings.TrimSpace(clusterID), time.Now())
	if err != nil {
		return MobileStatus{}, err
	}
	if trusted.Body.WireGuard {
		return MobileStatus{}, errors.New("mobile enrollment currently requires a LAN invite")
	}
	job, err := NewJob(dir, invite, clusterID, Request{
		Name: deviceName, Platform: platform, DiskMiB: 1024, WeightsMiB: 256, CPUThreads: 2,
	})
	if err != nil {
		return MobileStatus{}, err
	}
	return mobileStatus(*job)
}

// AdvanceMobile submits or polls an existing claim and installs membership
// only after the approved certificate passes the normal desktop checks.
func AdvanceMobile(ctx context.Context, dir string) (MobileStatus, error) {
	lock, err := lockMobileEnrollment(ctx, dir)
	if err != nil {
		return MobileStatus{}, err
	}
	defer lock.Close()

	job, err := ReadJob(dir)
	if err != nil {
		return MobileStatus{}, err
	}
	if job.Invite.Body.WireGuard || job.Request.Platform != mobilePlatform() {
		return MobileStatus{}, errors.New("this is not a mobile LAN enrollment")
	}
	if err := job.Advance(ctx, dir); err != nil {
		return MobileStatus{}, err
	}
	if job.Status.State == Approved {
		if err := job.Install(dir); err != nil {
			return MobileStatus{}, err
		}
	}
	return mobileStatus(*job)
}

func ReadMobile(dir string) (MobileStatus, error) {
	job, err := ReadJob(dir)
	if err != nil {
		return MobileStatus{}, err
	}
	status, err := mobileStatus(*job)
	if err == nil && status.State == Approved {
		// A saved approval can precede writing the local membership.
		if _, statErr := os.Stat(filepath.Join(dir, PeerCert)); statErr != nil {
			if !errors.Is(statErr, os.ErrNotExist) {
				return MobileStatus{}, statErr
			}
			status.State = "install_required"
		}
	}
	return status, err
}

func mobileStatus(job Job) (MobileStatus, error) {
	desc, err := cluster.VerifyDescriptor(job.Invite.Body.Descriptor, job.ClusterID)
	if err != nil {
		return MobileStatus{}, err
	}
	csr, err := x509.ParseCertificateRequest(job.Request.CSR)
	if err != nil {
		return MobileStatus{}, err
	}
	key, ok := csr.PublicKey.(ed25519.PublicKey)
	if !ok {
		return MobileStatus{}, errors.New("mobile enrollment requires an Ed25519 identity")
	}
	digest := sha256.Sum256(key)
	state := job.Status.State
	if state == "" {
		state = "unsubmitted"
	}
	return MobileStatus{
		Cluster: desc.Body.ID, ClusterName: desc.Body.Name, CatalogKey: desc.Body.Key,
		Device: hex.EncodeToString(digest[:]), State: state, RequesterOnly: job.Invite.Body.RequesterOnly,
	}, nil
}

func lockMobileEnrollment(ctx context.Context, dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(dir, ".mobile-enrollment.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := filelock.Acquire(ctx, file); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}
