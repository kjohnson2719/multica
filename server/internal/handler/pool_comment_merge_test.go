package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// A queued pooled run on member A's personal machine is re-attributed to
// member B when B's comment folds into it. The pool originator must follow the
// attribution, and the run must leave A's machine: A's laptop may only run A's
// own runs.
func TestPooledCommentMergeMovesPoolOriginatorAndRelocates(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	memberA := dbfx.User(t, "pool merge member a", "pool-merge-a-"+uuid.NewString()+"@example.com")
	dbfx.Member(t, testWorkspaceID, memberA, "member")
	laptopA := dbfx.Runtime(t, "member a laptop", testutil.Cols{
		"runtime_mode": "local", "provider": "claude", "daemon_id": "pool-merge-a-" + uuid.NewString(),
		"pool_role": "personal", "owner_id": memberA,
	})
	team := dbfx.Runtime(t, "pool merge team server", testutil.Cols{
		"runtime_mode": "local", "provider": "claude", "daemon_id": "pool-merge-team-" + uuid.NewString(),
		"pool_role": "team",
	})
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `UPDATE agent_runtime SET pool_role = 'none' WHERE id = ANY($1::uuid[])`, []string{laptopA, team})
	})
	agentID := dbfx.Agent(t, "pool merge agent", "", testutil.Cols{
		"placement_mode": "pooled", "pool_provider": "claude", "max_concurrent_tasks": 5,
	})
	issueID := dbfx.Issue(t, "pool merge issue", testutil.Cols{"assignee_type": "agent", "assignee_id": agentID})
	commentA := dbfx.Comment(t, issueID, "please do X", testutil.Cols{"author_type": "member", "author_id": memberA})
	commentB := dbfx.Comment(t, issueID, "also do Y", testutil.Cols{"author_type": "member", "author_id": testUserID})
	dbfx.Exec(t, `UPDATE comment SET parent_id = $2 WHERE id = $1`, commentB, commentA)
	taskID := dbfx.Task(t, agentID, testutil.Cols{
		"runtime_id": laptopA, "issue_id": issueID, "status": "queued", "trigger_comment_id": commentA,
		"originator_user_id": memberA, "accountable_user_id": memberA, "originator_source": "direct_human",
		"placement": testutil.Raw(fmt.Sprintf(`'{"rule":"personal","placed_at":"2026-12-11T00:00:00Z","pool_originator":"%s"}'::jsonb`, memberA)),
	})

	agent, err := testHandler.Queries.GetAgent(ctx, parseUUID(agentID))
	if err != nil {
		t.Fatalf("get agent: %v", err)
	}
	issue := db.Issue{ID: parseUUID(issueID), WorkspaceID: parseUUID(testWorkspaceID)}
	trigger := commentAgentTrigger{Agent: agent, Source: commentTriggerSourceIssueAssignee}
	if result := testHandler.mergeCommentIntoPendingTask(ctx, issue, trigger, parseUUID(commentB), pgtype.Text{}); result != commentMergeSucceeded {
		t.Fatalf("merge result = %d, want commentMergeSucceeded", result)
	}

	var runtimeID, originator string
	var raw []byte
	dbfx.QueryRow(t, `SELECT runtime_id::text, COALESCE(originator_user_id::text, ''), placement FROM agent_task_queue WHERE id = $1`, taskID).
		Scan(&runtimeID, &originator, &raw)
	if originator != testUserID {
		t.Fatalf("originator = %s, want the new commenter %s", originator, testUserID)
	}
	var placement service.TaskPlacement
	if err := json.Unmarshal(raw, &placement); err != nil {
		t.Fatalf("decode placement %s: %v", raw, err)
	}
	if placement.PoolOriginator != testUserID {
		t.Fatalf("pool_originator = %q, want the new commenter %s (raw %s)", placement.PoolOriginator, testUserID, raw)
	}
	// A's laptop can no longer run it.
	eligible, err := testHandler.Queries.IsPoolRuntimeEligible(ctx, db.IsPoolRuntimeEligibleParams{
		AgentID: parseUUID(agentID), RuntimeID: parseUUID(laptopA), OriginatorUserID: parseUUID(testUserID),
	})
	if err != nil || eligible {
		t.Fatalf("A's laptop eligible for B's run = %v, %v; want false", eligible, err)
	}
	if claimed, err := testHandler.TaskService.ClaimTaskForRuntime(ctx, parseUUID(laptopA)); err != nil || claimed != nil {
		t.Fatalf("claim on A's laptop = %+v, %v; want nothing", claimed, err)
	}
	// And the run left A's laptop for the team server.
	if runtimeID != team {
		t.Fatalf("task runtime = %s, want relocated to team server %s (A's laptop is %s)", runtimeID, team, laptopA)
	}
	if placement.MoveReason != service.PoolMoveReasonOriginatorChanged || placement.MovedFrom != laptopA {
		t.Fatalf("placement moved_from=%q move_reason=%q, want %s/%s", placement.MovedFrom, placement.MoveReason, laptopA, service.PoolMoveReasonOriginatorChanged)
	}
}
