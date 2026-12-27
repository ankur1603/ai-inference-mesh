package peerstage

import (
	"context"
	"time"

	"golang.org/x/sync/errgroup"

	"ai-inference-mesh/internal/inference"
)

// Availability is a point-in-time coverage check from one requester.
type Availability struct {
	Model      string               `json:"model"`
	Bundle     string               `json:"bundle"`
	Kind       inference.Capability `json:"capability,omitempty"`
	State      string               `json:"state"`
	Stages     []StageAvailability  `json:"stages"`
	Redundancy string               `json:"redundancy,omitempty"`
	Caches     []PeerAvailability   `json:"caches,omitempty"`
}

func (a Availability) Ready() bool { return a.State == readyState }

func (a Availability) CanStart() bool {
	return a.Ready() || a.State == coldRouteState || a.State == downloadState
}

// StaticAvailability checks the addresses of an explicitly configured route.
func (r *Router) StaticAvailability(ctx context.Context) Availability {
	stages, err := r.candidates(ctx)
	if err != nil {
		return Availability{Model: r.model, State: "Check incomplete"}
	}
	return Inspect(ctx, StatusQuery{Model: r.model, Bundle: r.bundle, Stages: len(stages)},
		func(_ context.Context, _, _ string, rank int) ([]string, error) { return stages[rank], nil }, r.credentials)
}

type StageAvailability struct {
	Rank  int                `json:"rank"`
	State string             `json:"state"`
	Peers []PeerAvailability `json:"peers"`
}

type PeerAvailability struct {
	Address        string        `json:"address"`
	Identity       *PeerIdentity `json:"identity,omitempty"`
	State          string        `json:"state"`
	ActiveSessions int           `json:"active_sessions"`
	SessionLimit   int           `json:"session_limit,omitempty"`
	ContextLimit   int           `json:"context_limit,omitempty"`
	DynamicContext bool          `json:"dynamic_context,omitempty"`
	stage          stageInfo
}

// LayerRange returns the half-open layer range reported by a staged provider.
func (p PeerAvailability) LayerRange() (start, end int, ok bool) {
	return p.stage.Start, p.stage.End, p.stage.End > p.stage.Start
}

type StatusQuery struct {
	Model, Bundle string
	Stages        int
	Capability    inference.Capability
	Residency     func(context.Context, int) StageResidency
}

type StageResidency int

const (
	StageResidencyUnknown StageResidency = iota
	StageResidencyCached
	StageResidencyDownload
)

const (
	readyState        = "Ready"
	busyState         = "Busy"
	missingState      = "No providers found"
	unreachableState  = "Unreachable"
	incompatibleState = "Incompatible"
	timeoutState      = "Check timed out"
	coldState         = "Cached · cold"
	coldRouteState    = "Cold start available"
	downloadState     = "Download required"
)

func Inspect(ctx context.Context, query StatusQuery, lookup StageLookup, credentials Credentials) Availability {
	status := Availability{Model: query.Model, Bundle: query.Bundle, Kind: query.Capability}
	if query.Stages < 1 || query.Stages > 256 {
		status.State = "Stage count outside status check limit"
		return status
	}
	status.Stages = make([]StageAvailability, query.Stages)
	group := new(errgroup.Group)
	group.SetLimit(6)
	if query.Capability == inference.WholeText {
		group.Go(func() error {
			addresses, err := lookup(ctx, ArtifactProviderAlias(query.Model), query.Bundle, 0)
			if err != nil {
				return nil
			}
			caches := make([]PeerAvailability, len(addresses))
			checks := new(errgroup.Group)
			checks.SetLimit(4)
			for i, address := range addresses {
				checks.Go(func() error {
					caches[i] = probePeer(ctx, credentials, query, 0, address, true)
					return nil
				})
			}
			_ = checks.Wait()
			status.Caches = caches
			return nil
		})
	}
	for rank := range status.Stages {
		group.Go(func() error {
			status.Stages[rank] = inspectRank(ctx, query, lookup, credentials, rank)
			return nil
		})
	}
	_ = group.Wait()
	status.State = coverage(query, status.Stages)
	if status.State == "Missing coverage" {
		var cold, download bool
		complete := true
		for _, stage := range status.Stages {
			cold = cold || stage.State == coldState
			download = download || stage.State == downloadState
			complete = complete && (stage.State == coldState || stage.State == readyState || stage.State == downloadState)
		}
		if download && complete {
			status.State = downloadState
		} else if cold && complete {
			status.State = coldRouteState
		}
	}
	if status.Ready() {
		status.Redundancy = readyRedundancy(query, status.Stages)
	}
	return status
}

func inspectRank(ctx context.Context, query StatusQuery, lookup StageLookup, credentials Credentials, rank int) StageAvailability {
	status := StageAvailability{Rank: rank, Peers: []PeerAvailability{}}
	key := query.Capability.ProviderAlias(query.Model)
	addresses, err := lookup(ctx, key, query.Bundle, rank)
	if ctx.Err() != nil {
		status.State = timeoutState
		return status
	}
	if err != nil {
		status.State = "Discovery error"
		return status
	}
	if len(addresses) == 0 {
		status.State = missingState
		if query.Residency != nil {
			switch query.Residency(ctx, rank) {
			case StageResidencyCached:
				status.State = coldState
			case StageResidencyDownload:
				status.State = downloadState
			}
		}
		return status
	}

	status.Peers = make([]PeerAvailability, len(addresses))
	group := new(errgroup.Group)
	group.SetLimit(2)
	for index, address := range addresses {
		group.Go(func() error {
			status.Peers[index] = probePeer(ctx, credentials, query, rank, address, false)
			return nil
		})
	}
	_ = group.Wait()
	status.State = "No compatible peer reachable"
	for _, peer := range status.Peers {
		switch peer.State {
		case readyState:
			status.State = readyState
			return status
		case busyState:
			status.State = busyState
		case timeoutState:
			if status.State != busyState {
				status.State = timeoutState
			}
		}
	}
	return status
}

// ReplacementReady verifies that the specified peer is accepting sessions
// for this exact rank and signed bundle.
func ReplacementReady(ctx context.Context, credentials Credentials, query StatusQuery, rank int, address, expected string) bool {
	candidate := probePeer(ctx, credentials, query, rank, address, false)
	return candidate.State == readyState && candidate.Identity != nil && candidate.Identity.ID == expected
}

// HasRetainedReplica verifies a ready peer with a lower stable identity. A
// deterministic order keeps two idle workers from retiring each other's backup.
func HasRetainedReplica(ctx context.Context, credentials Credentials, query StatusQuery, rank int, addresses []string, owner string) bool {
	for _, address := range addresses {
		candidate := probePeer(ctx, credentials, query, rank, address, false)
		if candidate.State == readyState && candidate.Identity != nil && candidate.Identity.ID != "" && candidate.Identity.ID < owner {
			return true
		}
	}
	return false
}

func probePeer(ctx context.Context, credentials Credentials, query StatusQuery, rank int, address string, cached bool) PeerAvailability {
	result := PeerAvailability{Address: address, State: unreachableState}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	peer, err := credentials.connect(probeCtx, address, "status")
	if err != nil {
		if ctx.Err() != nil {
			result.State = timeoutState
		}
		return result
	}
	defer peer.close()
	deadline, _ := probeCtx.Deadline()
	_ = peer.stream.SetDeadline(deadline)
	request := frame{Kind: "status"}
	if cached {
		request = frame{Kind: "cache_status", Model: query.Model, Bundle: query.Bundle}
	} else if query.Capability == inference.WholeText {
		request = frame{Kind: "whole_status", Model: query.Model, Bundle: query.Bundle}
	} else if query.Capability.IsSpeech() {
		request = frame{
			Kind: "speech_status", Model: query.Model, Bundle: query.Bundle,
			Expert: &inference.SpeechRequest{Capability: query.Capability},
		}
	}
	if err := writeFrame(peer.stream, request, nil); err != nil {
		return result
	}
	report, _, err := readFrameLimit(peer.stream, 0)
	if err != nil {
		if ctx.Err() != nil {
			result.State = timeoutState
		}
		return result
	}
	if cached || query.Capability == inference.WholeText {
		kind := "whole_info"
		if cached {
			kind = "cache_info"
		}
		if report.Kind != kind || report.Model != query.Model || report.Bundle != query.Bundle {
			result.State = incompatibleState
			return result
		}
	} else if query.Capability.IsSpeech() {
		if report.Kind != "speech_info" || report.Model != query.Model || report.Bundle != query.Bundle ||
			report.Expert == nil || report.Expert.Capability != query.Capability {
			result.State = incompatibleState
			return result
		}
	} else {
		if report.Kind != "info" || report.Stage == nil || (query.Bundle != "" && report.Stage.Bundle != query.Bundle) ||
			!compatibleStage(query.Model, *report.Stage, *report.Stage, rank, query.Stages, report.Stage.Start) {
			result.State = incompatibleState
			return result
		}
		result.stage = *report.Stage
		result.ContextLimit, result.DynamicContext = report.Stage.ContextLimit, report.DynamicContext
		if 0 < report.SessionLimit && report.SessionLimit <= 8 &&
			0 <= report.ActiveSessions && report.ActiveSessions <= report.SessionLimit {
			result.ActiveSessions, result.SessionLimit = report.ActiveSessions, report.SessionLimit
		}
	}
	if report.Peer != nil && len(report.Peer.Name) <= 80 && len(report.Peer.ID) <= 128 {
		if len(report.Peer.Host) > 80 {
			report.Peer.Host = ""
		}
		result.Identity = report.Peer
	}
	result.State = readyState
	if cached {
		result.State = "Cached"
	} else if report.Busy {
		result.State = busyState
	}
	return result
}

func coverage(query StatusQuery, stages []StageAvailability) string {
	for _, stage := range stages {
		if stage.State == timeoutState || stage.State == "Discovery error" {
			return "Check incomplete"
		}
	}
	for _, stage := range stages {
		if stage.State != readyState && stage.State != busyState {
			return "Missing coverage"
		}
	}
	if query.Capability.IsSpeech() || query.Capability == inference.WholeText {
		return stages[0].State
	}
	if hasCompatibleRoute(query.Model, stages, false) {
		return readyState
	}
	if hasCompatibleRoute(query.Model, stages, true) {
		return busyState
	}
	return "Incompatible stage layout"
}

func hasCompatibleRoute(model string, stages []StageAvailability, includeBusy bool) bool {
	usable := func(peer PeerAvailability) bool {
		return peer.State == readyState || (includeBusy && peer.State == busyState)
	}
	return hasRoute(model, stages, usable)
}

// Count standby routes after losing any one reported host. Peers with unknown
// host placement cannot establish that their backups run on another machine.
func readyRedundancy(query StatusQuery, stages []StageAvailability) string {
	hosts := make(map[string]struct{})
	unknown := false
	for _, stage := range stages {
		for _, peer := range stage.Peers {
			if peer.State != readyState {
				continue
			}
			if peer.Identity == nil || peer.Identity.Host == "" {
				unknown = true
				continue
			}
			hosts[peer.Identity.Host] = struct{}{}
		}
	}
	for lost := range hosts {
		usable := func(peer PeerAvailability) bool {
			return peer.State == readyState && peer.Identity != nil && peer.Identity.Host != "" && peer.Identity.Host != lost
		}
		covered := false
		if query.Capability.IsSpeech() || query.Capability == inference.WholeText {
			for _, peer := range stages[0].Peers {
				covered = covered || usable(peer)
			}
		} else {
			covered = hasRoute(query.Model, stages, usable)
		}
		if !covered {
			if unknown {
				return "Backup placement unknown"
			}
			return "Ready without backup"
		}
	}
	if len(hosts) == 0 {
		return "Backup placement unknown"
	}
	return "Ready with backup"
}

func hasRoute(model string, stages []StageAvailability, usable func(PeerAvailability) bool) bool {
	return compatibleRoute(model, stages, usable) != nil
}

func compatibleRoute(model string, stages []StageAvailability, usable func(PeerAvailability) bool) []PeerAvailability {
	if len(stages) == 0 {
		return nil
	}
	for _, ingress := range stages[0].Peers {
		first := ingress.stage
		if !usable(ingress) || !compatibleStage(model, first, first, 0, len(stages), 0) {
			continue
		}
		byEnd := make([]map[int]PeerAvailability, len(stages))
		byEnd[0] = map[int]PeerAvailability{first.End: ingress}
		for rank := 1; rank < len(stages) && len(byEnd[rank-1]) != 0; rank++ {
			next := make(map[int]PeerAvailability)
			for _, peer := range stages[rank].Peers {
				part := peer.stage
				_, reachable := byEnd[rank-1][part.Start]
				_, selected := next[part.End]
				if reachable && !selected && usable(peer) && compatibleStage(model, first, part, rank, len(stages), part.Start) {
					next[part.End] = peer
				}
			}
			byEnd[rank] = next
		}
		if _, ok := byEnd[len(stages)-1][first.Layers]; ok {
			path := make([]PeerAvailability, len(stages))
			end := first.Layers
			for rank := len(stages) - 1; rank >= 0; rank-- {
				path[rank] = byEnd[rank][end]
				end = path[rank].stage.Start
			}
			return path
		}
	}
	return nil
}
