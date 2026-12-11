package handler

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

// pooledDeliveryFixture is a personal pool machine owned by testUserID and a
// pooled agent owned by another member. The bound owner fence would refuse
// this pair on a private runtime; only pool eligibility can admit it.
type pooledDeliveryFixture struct {
	runtimeID, agentID, otherID string
}

func newPooledDeliveryFixture(t *testing.T, name string) pooledDeliveryFixture {
	t.Helper()
	otherID := dbfx.User(t, name+" agent owner", "pool-delivery-"+uuid.NewString()+"@example.com")
	dbfx.Member(t, testWorkspaceID, otherID, "member")
	runtimeID := dbfx.Runtime(t, name+" laptop", testutil.Cols{
		"runtime_mode": "local",
		"provider":     "claude",
		"daemon_id":    "pool-delivery-" + uuid.NewString(),
		"pool_role":    "personal",
		"visibility":   "private",
		"owner_id":     testUserID,
	})
	agentID := dbfx.Agent(t, name+" pooled agent", "", testutil.Cols{
		"placement_mode": "pooled",
		"pool_provider":  "claude",
		"owner_id":       otherID,
	})
	return pooledDeliveryFixture{runtimeID: runtimeID, agentID: agentID, otherID: otherID}
}

// task queues a pooled task on the laptop whose placement names poolOriginator.
func (f pooledDeliveryFixture) task(t *testing.T, poolOriginator string) string {
	t.Helper()
	return dbfx.Task(t, f.agentID, testutil.Cols{
		"runtime_id": f.runtimeID,
		"issue_id":   dbfx.Issue(t, "pooled delivery issue"),
		"placement":  testutil.Raw(fmt.Sprintf(`'{"rule":"personal","pool_originator":"%s"}'::jsonb`, poolOriginator)),
	})
}

func (f pooledDeliveryFixture) runtimeRow(t *testing.T, ctx context.Context) db.AgentRuntime {
	t.Helper()
	runtime, err := testHandler.Queries.GetAgentRuntimeForWorkspace(ctx, db.GetAgentRuntimeForWorkspaceParams{
		ID: parseUUID(f.runtimeID), WorkspaceID: parseUUID(testWorkspaceID),
	})
	if err != nil {
		t.Fatalf("load runtime: %v", err)
	}
	return runtime
}

func assertPooledDeliveryDenied(t *testing.T, failure *claimBuildFailure, taskID string) {
	t.Helper()
	if failure == nil || failure.outcome != "error_runtime_access_denied" || failure.status != http.StatusForbidden || !failure.settled {
		t.Fatalf("failure = %+v, want settled error_runtime_access_denied", failure)
	}
	var tokenCount int
	dbfx.QueryRow(t, `SELECT count(*) FROM task_token WHERE task_id = $1`, taskID).Scan(&tokenCount)
	if tokenCount != 0 {
		t.Fatalf("task token count = %d, want 0", tokenCount)
	}
	var status, failureReason string
	dbfx.QueryRow(t, `SELECT status, failure_reason FROM agent_task_queue WHERE id = $1`, taskID).Scan(&status, &failureReason)
	if status != "failed" || failureReason != taskfailure.ReasonRuntimeAccessDenied.String() {
		t.Fatalf("task = %s/%s, want failed/%s", status, failureReason, taskfailure.ReasonRuntimeAccessDenied)
	}
}

func TestPooledClaimDeliveryPersonalRuntimeOwnerIsOriginator(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	f := newPooledDeliveryFixture(t, "Pool owner originator")
	taskID := f.task(t, testUserID)

	task, err := testHandler.TaskService.ClaimTaskForRuntime(ctx, parseUUID(f.runtimeID))
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if task == nil || uuidToString(task.ID) != taskID {
		t.Fatalf("claimed %+v, want %s", task, taskID)
	}
	req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+f.runtimeID+"/tasks/claim", nil)
	resp, _, _, _, failure, err := testHandler.finalizeClaimDeliveryForTestWithRuntime(req, task, f.runtimeRow(t, ctx), f.runtimeID, testWorkspaceID)
	if err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if failure != nil {
		t.Fatalf("delivery failure = %+v, want the owner's own pooled run delivered", failure)
	}
	if resp.AuthToken == "" {
		t.Fatal("delivered pooled task carries no task token")
	}
	// Identity stays the runtime owner.
	var tokenUser string
	dbfx.QueryRow(t, `SELECT user_id::text FROM task_token WHERE task_id = $1`, taskID).Scan(&tokenUser)
	if tokenUser != testUserID || resp.RuntimeOwnerID != testUserID {
		t.Fatalf("token user = %s, runtime owner = %s, want runtime owner %s", tokenUser, resp.RuntimeOwnerID, testUserID)
	}
}

func TestPooledClaimDeliveryPersonalRuntimeOtherOriginator(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	f := newPooledDeliveryFixture(t, "Pool other originator")
	taskID := f.task(t, f.otherID)

	// The SQL fence keeps someone else's run off this laptop.
	if task, err := testHandler.TaskService.ClaimTaskForRuntime(ctx, parseUUID(f.runtimeID)); err != nil || task != nil {
		t.Fatalf("claim = %+v, %v; want nothing claimable", task, err)
	}

	// Should one get dispatched anyway (a race with placement), delivery refuses it.
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'dispatched', dispatched_at = now(), first_dispatched_at = now() WHERE id = $1`, taskID)
	task, err := testHandler.Queries.GetAgentTask(ctx, parseUUID(taskID))
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+f.runtimeID+"/tasks/claim", nil)
	_, _, _, _, failure, err := testHandler.finalizeClaimDeliveryForTestWithRuntime(req, &task, f.runtimeRow(t, ctx), f.runtimeID, testWorkspaceID)
	if err != nil {
		t.Fatalf("finalize: %v", err)
	}
	assertPooledDeliveryDenied(t, failure, taskID)
}

// The locked delivery gate re-checks eligibility: a machine that leaves the
// pool between response assembly and token minting never gets the task.
func TestPooledClaimDeliveryRuntimeLeftPoolBeforeFinalize(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	f := newPooledDeliveryFixture(t, "Pool left before finalize")
	taskID := f.task(t, testUserID)

	task, err := testHandler.TaskService.ClaimTaskForRuntime(ctx, parseUUID(f.runtimeID))
	if err != nil || task == nil {
		t.Fatalf("claim = %+v, %v; want the task", task, err)
	}
	runtime := f.runtimeRow(t, ctx)
	req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+f.runtimeID+"/tasks/claim", nil)
	resp, deliveredCommentIDs, _, _, _, buildFailure := testHandler.buildClaimedTaskResponse(req, task, runtime, f.runtimeID, testWorkspaceID)
	if buildFailure != nil {
		t.Fatalf("build failure = %+v, want a built response", buildFailure)
	}

	dbfx.Exec(t, `UPDATE agent_runtime SET pool_role = 'none' WHERE id = $1`, f.runtimeID)

	tokenStr, err := auth.GenerateAgentTaskToken()
	if err != nil {
		t.Fatalf("token: %v", err)
	}
	_, failure, err := testHandler.finalizeClaimDelivery(ctx, task, runtime, f.runtimeID, testWorkspaceID, &resp, db.CreateTaskTokenParams{
		ID:          dbid.NewV7(),
		TokenHash:   auth.HashToken(tokenStr),
		TaskID:      task.ID,
		AgentID:     task.AgentID,
		WorkspaceID: parseUUID(resp.WorkspaceID),
		UserID:      runtime.OwnerID,
		ExpiresAt:   pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true},
	}, deliveredCommentIDs, false, nil)
	if err != nil {
		t.Fatalf("finalize: %v", err)
	}
	assertPooledDeliveryDenied(t, failure, taskID)
}
