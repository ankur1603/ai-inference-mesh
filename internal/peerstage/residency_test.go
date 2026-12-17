package peerstage

import (
	"errors"
	"testing"
	"time"

	"ai-inference-mesh/internal/inference"
)

func TestIdleDrainLeavesActiveSessionRunning(t *testing.T) {
	stage := &stageServer{active: make(map[string]*stageSession), limit: 2, lastActive: time.Now().Add(-time.Hour)}
	if err := stage.admit(&stageSession{id: "existing"}); err != nil {
		t.Fatal(err)
	}
	if stage.drainIdle(time.Minute) {
		t.Fatal("idle retirement drained a stage with active work")
	}
	stage.release("existing")
	if stage.drainIdle(time.Minute) {
		t.Fatal("the idle timer did not reset after the last session")
	}
	stage.lastActive = time.Now().Add(-time.Hour)
	if !stage.drainIdle(time.Minute) {
		t.Fatal("an idle stage could not enter drain")
	}
	if err := stage.admit(&stageSession{id: "new"}); !errors.Is(err, inference.ErrBusy) {
		t.Fatalf("reservation during retirement: %v", err)
	}
}
