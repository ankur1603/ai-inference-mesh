package telemetry

import (
	"context"
	"sync/atomic"
	"time"
)

const stageDecisionLimit = 96

// StageDecision carries bounded, machine-readable placement details in the
// existing authenticated node diagnostics response.
type StageDecision struct {
	Model          string `json:"model"`
	Bundle         string `json:"bundle"`
	Rank           int    `json:"rank"`
	Action         string `json:"action"`
	Reason         string `json:"reason,omitempty"`
	ConflictStage  string `json:"conflict_stage,omitempty"`
	RequiredBytes  int64  `json:"required_bytes,omitempty"`
	AvailableBytes int64  `json:"available_bytes,omitempty"`
	ExpectedBytes  int64  `json:"expected_bytes,omitempty"`
	TransferBytes  int64  `json:"transfer_bytes,omitempty"`
	ReusedBytes    int64  `json:"reused_bytes,omitempty"`
}

func RecordStageDecision(ctx context.Context, item StageDecision) {
	l := LogsFromContext(ctx)
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.decisions) - 1; i >= 0; i-- {
		prior := l.decisions[i].Stage
		if prior.Model == item.Model && prior.Bundle == item.Bundle && prior.Rank == item.Rank {
			// Periodic reconciliation should not flood the history.
			if *prior == item && time.Since(l.decisions[i].Time) < time.Minute {
				return
			}
			break
		}
	}
	if len(l.decisions) == stageDecisionLimit {
		copy(l.decisions, l.decisions[1:])
		l.decisions = l.decisions[:stageDecisionLimit-1]
	}
	l.decisions = append(l.decisions, NodeLogEntry{Time: time.Now().UTC(), Source: "placement", Stage: &item})
}

type transferCountKey struct{}

type stageTransfer struct {
	expected   atomic.Int64
	bytes      atomic.Int64
	reused     atomic.Int64
	reportedAt atomic.Int64
	progress   func(int64, int64, int64)
}

// CountStageTransfer tracks actual payload bytes for one installation attempt.
func CountStageTransfer(ctx context.Context, progress func(transferred, expected, reused int64)) (context.Context, func() int64) {
	transfer := &stageTransfer{progress: progress}
	return context.WithValue(ctx, transferCountKey{}, transfer), transfer.bytes.Load
}

func recordStageTransfer(ctx context.Context, n int) {
	transfer, _ := ctx.Value(transferCountKey{}).(*stageTransfer)
	if transfer == nil || n <= 0 {
		return
	}
	total := transfer.bytes.Add(int64(n))
	last := transfer.reportedAt.Load()
	now := time.Now().UnixNano()
	if transfer.progress != nil && now-last >= int64(2*time.Second) && transfer.reportedAt.CompareAndSwap(last, now) {
		transfer.progress(total, transfer.expected.Load(), transfer.reused.Load())
	}
}
