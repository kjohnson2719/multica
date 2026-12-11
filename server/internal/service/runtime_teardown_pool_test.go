package service

import (
	"context"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Deleting a runtime re-places its queued pooled tasks instead of cancelling
// them; only what could not move (and the bound agents' work) is cancelled by
// the teardown that follows.
func TestTeardownRelocatesQueuedPooledTasks(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	dying := p.poolRuntime(t, "dying server", "dying")
	staying := p.poolRuntime(t, "staying server", "staying")
	pooledAgent := p.pooledAgent(t, "teardown pooled agent")
	pooledTask := p.pooledTask(t, pooledAgent, dying, "", placementJSON(PlacementTeam, time.Now(), ""))

	// A bound agent's queued task on the same runtime is still cancelled.
	boundAgent := p.fx.Agent(t, "teardown bound agent", dying, testutil.Cols{"runtime_mode": "local"})
	boundTask := p.fx.Task(t, boundAgent, testutil.Cols{"runtime_id": dying, "issue_id": p.fx.Issue(t, "bound teardown work")})

	p.svc.RelocatePooledTasksBeforeTeardown(ctx, util.MustParseUUID(dying))

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx)
	res, err := TeardownRuntime(ctx, db.New(tx), util.MustParseUUID(dying), RuntimeTeardownOptions{CancelNonTerminalTasks: true})
	if err != nil {
		t.Fatalf("TeardownRuntime: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}

	assertMoved(t, p.taskPlacement(t, pooledTask), staying, dying, "runtime_deleted")
	for _, c := range res.CancelledTasks {
		if util.UUIDToString(c.ID) == pooledTask {
			t.Fatalf("teardown cancelled the relocated pooled task %s", pooledTask)
		}
	}
	if got := p.taskStatus(t, boundTask); got != "cancelled" {
		t.Fatalf("bound task status = %q, want cancelled", got)
	}
}

// With nowhere else to go the pooled task stays, and the teardown cancels it
// exactly as before (the machine is gone).
func TestTeardownRelocatesQueuedPooledTasksNowhereToGo(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	dying := p.poolRuntime(t, "lonely server", "lonely")
	pooledAgent := p.pooledAgent(t, "teardown lonely agent")
	pooledTask := p.pooledTask(t, pooledAgent, dying, "", placementJSON(PlacementTeam, time.Now(), ""))

	p.svc.RelocatePooledTasksBeforeTeardown(ctx, util.MustParseUUID(dying))
	if got := p.taskPlacement(t, pooledTask); got.runtimeID != dying || got.status != "queued" {
		t.Fatalf("task = %+v, want still queued on %s", got, dying)
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx)
	if _, err := TeardownRuntime(ctx, db.New(tx), util.MustParseUUID(dying), RuntimeTeardownOptions{CancelNonTerminalTasks: true}); err != nil {
		t.Fatalf("TeardownRuntime: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if got := p.taskStatus(t, pooledTask); got != "cancelled" {
		t.Fatalf("stranded pooled task status = %q, want cancelled", got)
	}
}

// A nil service (handlers built without one) is a no-op, not a panic.
func TestTeardownRelocatesQueuedPooledTasksNilService(t *testing.T) {
	var s *TaskService
	s.RelocatePooledTasksBeforeTeardown(context.Background())
}
