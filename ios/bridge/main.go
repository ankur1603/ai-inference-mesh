// Package main exposes the existing Go enrollment client to the iOS app.
package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/meshterms"
	"ai-inference-mesh/internal/peerstage"
)

type result struct {
	Enrollment *enrollment.MobileStatus `json:"enrollment,omitempty"`
	Error      string                   `json:"error,omitempty"`
}

func response(status enrollment.MobileStatus, err error) *C.char {
	r := result{Enrollment: &status}
	if err != nil {
		r = result{Error: err.Error()}
	}
	raw, _ := json.Marshal(r)
	return C.CString(string(raw))
}

//export MeshTermsDocument
func MeshTermsDocument() *C.char {
	raw, _ := json.Marshal(meshterms.Documents())
	return C.CString(string(raw))
}

//export MeshEnrollmentPreviewRequester
func MeshEnrollmentPreviewRequester(clusterID *C.char, invite unsafe.Pointer, length C.int) *C.char {
	if invite == nil || length < 1 || length > cluster.MaxInviteBytes {
		return C.CString(`{"error":"Invalid Mesh invitation size."}`)
	}
	status, err := enrollment.PreviewRequesterInvite(C.GoBytes(invite, length), C.GoString(clusterID))
	return response(status, err)
}

//export MeshEnrollmentBegin
func MeshEnrollmentBegin(dir, clusterID, name *C.char, invite unsafe.Pointer, length C.int) *C.char {
	if invite == nil || length < 1 || length > cluster.MaxInviteBytes {
		return C.CString(`{"error":"Invalid Mesh invitation size."}`)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	status, err := enrollment.BeginMobile(ctx, C.GoString(dir), C.GoBytes(invite, length), C.GoString(clusterID), C.GoString(name))
	return response(status, err)
}

//export MeshEnrollmentRead
func MeshEnrollmentRead(dir *C.char) *C.char {
	status, err := enrollment.ReadMobile(C.GoString(dir))
	return response(status, err)
}

//export MeshEnrollmentAdvance
func MeshEnrollmentAdvance(dir *C.char) *C.char {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	status, err := enrollment.AdvanceMobile(ctx, C.GoString(dir))
	return response(status, err)
}

//export MeshEnrollmentProbe
func MeshEnrollmentProbe(dir, peer, model, bundle *C.char) *C.char {
	root := C.GoString(dir)
	status, err := enrollment.ReadMobile(root)
	if err != nil {
		return response(status, err)
	}
	if status.State != enrollment.Approved {
		return response(status, errors.New("approve mobile membership before contacting a Mesh peer"))
	}
	credentials, err := peerstage.LoadCredentials(filepath.Join(root, enrollment.PeerCA),
		filepath.Join(root, enrollment.PeerCert), filepath.Join(root, enrollment.PeerKey))
	if err != nil {
		return response(status, err)
	}
	defer credentials.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	ready, err := peerstage.ReadyWhole(ctx, func(context.Context, string, string, int) ([]string, error) {
		return []string{C.GoString(peer)}, nil
	}, credentials, C.GoString(model), C.GoString(bundle))
	if err == nil && !ready {
		err = errors.New("the enrolled device could not authenticate to the expected Mesh peer")
	}
	return response(status, err)
}

type runningStage struct {
	stop      context.CancelFunc
	done      chan struct{}
	completed atomic.Bool
}

var mobileStages sync.Map

//export MeshStageStart
func MeshStageStart(dir, assignmentPath, endpoint, identifier *C.char, singleRequestDeadline C.longlong) *C.char {
	address, err := startMobileStage(C.GoString(dir), C.GoString(assignmentPath), C.GoString(endpoint), C.GoString(identifier), int64(singleRequestDeadline))
	var result struct {
		Address string `json:"address,omitempty"`
		Error   string `json:"error,omitempty"`
	}
	if err != nil {
		result.Error = err.Error()
	} else {
		result.Address = address
	}
	raw, _ := json.Marshal(result)
	return C.CString(string(raw))
}

func startMobileStage(root, assignmentPath, endpoint, id string, singleRequestDeadline int64) (string, error) {
	status, err := enrollment.ReadMobile(root)
	if err != nil {
		return "", err
	}
	if status.State != enrollment.Approved {
		return "", errors.New("approve mobile membership before serving a stage")
	}
	if status.RequesterOnly {
		return "", errors.New("requester membership does not allow serving a stage")
	}
	job, err := enrollment.ReadJob(root)
	if err != nil {
		return "", err
	}
	if net.ParseIP(job.Status.IP) == nil {
		return "", errors.New("mobile membership has no valid listening address")
	}
	desc, err := cluster.ReadDescriptor(root)
	if err != nil {
		return "", err
	}
	file, err := os.Open(assignmentPath)
	if err != nil {
		return "", err
	}
	raw, err := io.ReadAll(io.LimitReader(file, (32<<10)+1))
	_ = file.Close()
	if err != nil {
		return "", err
	}
	assignment, err := cluster.VerifyMobileStageAssignment(raw, desc, status.Device, time.Now())
	if err != nil {
		return "", err
	}

	creds, err := peerstage.LoadCredentials(filepath.Join(root, enrollment.PeerCA),
		filepath.Join(root, enrollment.PeerCert), filepath.Join(root, enrollment.PeerKey))
	if err != nil {
		return "", err
	}
	deadline := time.Unix(assignment.Expires, 0)
	if singleRequestDeadline != 0 {
		requestDeadline := time.Unix(singleRequestDeadline, 0)
		if requestDeadline.Before(deadline) {
			deadline = requestDeadline
		}
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	stage := &runningStage{stop: cancel, done: make(chan struct{})}
	if _, busy := mobileStages.LoadOrStore(id, stage); busy {
		cancel()
		creds.Close()
		return "", errors.New("mobile stage is already running")
	}
	ready := make(chan string, 1)
	stopped := make(chan error, 1)
	go func() {
		defer close(stage.done)
		defer cancel()
		defer creds.Close()
		key, err := creds.MembershipKey(desc.Body.ID)
		if err != nil {
			stopped <- err
			return
		}
		certificate, verify := creds.DiscoveryProof(desc.Body.ID)
		family := "/ip4/"
		if net.ParseIP(job.Status.IP).To4() == nil {
			family = "/ip6/"
		}
		node, err := discovery.Open(ctx, discovery.Config{
			Cluster: desc.Body.ID, Identity: filepath.Join(root, "peer.identity"), PeerKey: key,
			Listen: family + job.Status.IP + "/tcp/0", Seeds: job.Invite.Body.Seeds,
			CatalogValidator: desc, Membership: &discovery.Membership{Certificate: certificate, Verify: verify, CanServe: creds.CanServe},
		})
		if err != nil {
			stopped <- err
			return
		}
		defer node.Close()
		var withdraw func() bool
		defer func() {
			if withdraw != nil {
				withdraw()
			}
		}()
		identity := peerstage.PeerIdentity{Name: job.Request.Name, ID: status.Device,
			Worker: &peerstage.WorkerProfile{OS: "ios", Arch: "arm64", Runtime: "llama.cpp", Slots: 1}}
		creds := creds.WithPeerStreams(node.WholeStreams(), node.StageStreams(), desc.Body.ID).
			WithStageServices(func(service string) peerstage.PeerStreams { return node.StageServiceStreams(service) })
		lookup := func(ctx context.Context, model, bundle string, rank int) ([]string, error) {
			return node.Find(ctx, discovery.Stage{Model: model, Bundle: bundle, Rank: rank})
		}
		var onSingleRequest func(bool)
		if singleRequestDeadline != 0 {
			log.Print("mobile stage is limited to a single inference request")
			onSingleRequest = func(success bool) {
				log.Printf("mobile stage finished its single inference request (success=%t)", success)
				stage.completed.Store(success)
				cancel()
			}
		}
		stopped <- peerstage.ServeMobileWorker(ctx, net.JoinHostPort(job.Status.IP, "0"), endpoint,
			creds, identity, assignment, lookup, func(reg peerstage.Registration) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				stage := discovery.Stage{Model: reg.Model, Bundle: reg.Bundle, Rank: reg.Rank}
				if err := node.Publish(stage, reg.Address); err != nil {
					return err
				}
				withdraw = context.AfterFunc(ctx, func() { node.Unpublish(stage) })
				ready <- reg.Address
				return nil
			}, onSingleRequest)
	}()
	timer := time.NewTimer(8 * time.Second)
	defer timer.Stop()
	select {
	case address := <-ready:
		return address, nil
	case err := <-stopped:
		mobileStages.CompareAndDelete(id, stage)
		if err != nil {
			return "", err
		}
		return "", errors.New("mobile stage stopped before it was ready")
	case <-timer.C:
		stage.stop()
		mobileStages.CompareAndDelete(id, stage)
		return "", errors.New("mobile stage did not become ready")
	}
}

//export MeshStageWait
func MeshStageWait(identifier *C.char) C.int {
	id := C.GoString(identifier)
	if value, ok := mobileStages.Load(id); ok {
		stage := value.(*runningStage)
		<-stage.done
		mobileStages.CompareAndDelete(id, stage)
		if stage.completed.Load() {
			return 1
		}
	}
	return 0
}

//export MeshStageStop
func MeshStageStop(identifier *C.char) {
	if value, ok := mobileStages.Load(C.GoString(identifier)); ok {
		value.(*runningStage).stop()
	}
}

//export MeshEnrollmentFree
func MeshEnrollmentFree(text *C.char) {
	C.free(unsafe.Pointer(text))
}

func main() {}
