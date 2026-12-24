package peerstage

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/localworker"
)

// ServeMobileWorker verifies the local worker's reported stage identity before
// opening an authenticated peer listener for an authorized assignment.
func ServeMobileWorker(ctx context.Context, address, endpoint string, creds Credentials, identity PeerIdentity,
	assignment cluster.MobileStageAssignment, lookup StageLookup, ready func(Registration) error, onSingleRequest func(bool)) error {
	var expected stageInfo
	if err := json.Unmarshal(assignment.Artifact, &expected); err != nil {
		return err
	}
	if expected.Rank < 1 || expected.Rank >= expected.Stages-1 ||
		expected.Start <= 0 || expected.End <= expected.Start || expected.End >= expected.Layers ||
		expected.ContextLimit < 1 || expected.ContextLimit > 2048 {
		return errors.New("invalid mobile middle-stage assignment")
	}
	return serveWorker(ctx, address, filepath.Dir(endpoint), assignment.Model, 1, creds, identity, lookup,
		ContextAdmission{ManagedDisk: true}, nil, ready, func(ctx context.Context) (net.Conn, error) {
			return localworker.DialStageLoopback(ctx, endpoint)
		}, func(actual stageInfo) error {
			if actual != expected {
				return errors.New("local worker stage identity does not match the signed assignment")
			}
			return nil
		}, onSingleRequest)
}
