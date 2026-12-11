package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// assertPlaced checks that taskID was queued on wantRuntime with placement rule
// wantRule recorded.
func (p *placementFixture) assertPlaced(t *testing.T, taskID pgtype.UUID, wantRuntime string, wantRule PlacementRule) {
	t.Helper()
	var runtimeID pgtype.UUID
	var raw []byte
	p.fx.QueryRow(t, `SELECT runtime_id, placement FROM agent_task_queue WHERE id = $1`, util.UUIDToString(taskID)).Scan(&runtimeID, &raw)
	if got := util.UUIDToString(runtimeID); got != wantRuntime {
		t.Errorf("task runtime = %s, want %s", got, wantRuntime)
	}
	if raw == nil {
		t.Fatalf("task placement is NULL, want rule %s", wantRule)
	}
	var placement TaskPlacement
	if err := json.Unmarshal(raw, &placement); err != nil {
		t.Fatalf("decode placement %s: %v", raw, err)
	}
	if placement.Rule != wantRule {
		t.Errorf("placement rule = %s, want %s", placement.Rule, wantRule)
	}
}

func (p *placementFixture) issueRow(t *testing.T, issueID string) db.Issue {
	t.Helper()
	issue, err := p.q.GetIssue(context.Background(), util.MustParseUUID(issueID))
	if err != nil {
		t.Fatalf("load issue: %v", err)
	}
	return issue
}

// personalRuntime inserts a personal pool runtime owned by the fixture user.
func (p *placementFixture) personalRuntime(t *testing.T, name, daemon string) string {
	t.Helper()
	return p.poolRuntime(t, name, daemon, testutil.Cols{"pool_role": "personal", "owner_id": p.userID})
}

func TestPooledIssueEnqueuePlacesOnTeam(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	team := p.poolRuntime(t, "team server", "team")
	agentID := p.pooledAgent(t, "pooled issue agent")
	issueID := p.fx.Issue(t, "pooled issue", testutil.Cols{"assignee_type": "agent", "assignee_id": agentID})

	task, err := p.svc.EnqueueTaskForIssue(ctx, p.issueRow(t, issueID))
	if err != nil {
		t.Fatalf("EnqueueTaskForIssue: %v", err)
	}
	p.assertPlaced(t, task.ID, team, PlacementTeam)
}

func TestPooledMentionEnqueue(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	p.poolRuntime(t, "team server", "team")
	mine := p.personalRuntime(t, "my laptop", "laptop")
	agentID := p.pooledAgent(t, "pooled mention agent")
	issueID := p.fx.Issue(t, "mention issue")
	commentID := p.fx.Comment(t, issueID, "@agent please look")

	task, err := p.svc.EnqueueTaskForMention(ctx, p.issueRow(t, issueID), util.MustParseUUID(agentID), util.MustParseUUID(commentID), OriginNamed)
	if err != nil {
		t.Fatalf("EnqueueTaskForMention: %v", err)
	}
	// The commenting member is the originator, so their own machine wins.
	p.assertPlaced(t, task.ID, mine, PlacementPersonal)
}

func TestPooledChatEnqueueUsesChatHome(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	p.poolRuntime(t, "idle server", "idle")
	home := p.poolRuntime(t, "chat home server", "chathome")
	agentID := p.pooledAgent(t, "pooled chat agent")
	// Load the home machine so the team rule alone would pick the idle one.
	p.fx.Task(t, agentID, testutil.Cols{"runtime_id": home, "status": "running"})
	chatID := p.fx.ChatSession(t, agentID, testutil.Cols{"runtime_id": home})
	session, err := p.q.GetChatSession(ctx, util.MustParseUUID(chatID))
	if err != nil {
		t.Fatalf("load chat session: %v", err)
	}

	task, err := p.svc.EnqueueChatTask(ctx, session, util.MustParseUUID(p.userID), false)
	if err != nil {
		t.Fatalf("EnqueueChatTask: %v", err)
	}
	p.assertPlaced(t, task.ID, home, PlacementHomeRuntime)
}

func TestPooledQuickCreateEnqueue(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	p.poolRuntime(t, "team server", "team")
	mine := p.personalRuntime(t, "my laptop", "laptop")
	agentID := p.pooledAgent(t, "pooled quick create agent")

	task, err := p.svc.EnqueueQuickCreateTask(ctx, util.MustParseUUID(p.workspaceID), util.MustParseUUID(p.userID),
		util.MustParseUUID(agentID), pgtype.UUID{}, "file a bug", "", "", pgtype.UUID{}, pgtype.UUID{}, nil)
	if err != nil {
		t.Fatalf("EnqueueQuickCreateTask: %v", err)
	}
	p.assertPlaced(t, task.ID, mine, PlacementPersonal)
}

func TestPooledAutopilotRunOnlyTeamOnly(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	team := p.poolRuntime(t, "team server", "team")
	// The autopilot creator's own machine is not eligible for a scheduled run:
	// no human started it.
	p.personalRuntime(t, "creator laptop", "laptop")
	agentID := p.pooledAgent(t, "pooled autopilot agent")
	autopilotID, runID := seedRunOnlyAutopilot(t, p.pool, p.workspaceID, agentID, p.userID)

	svc := NewAutopilotService(p.q, p.pool, events.New(), p.svc)
	ap, err := p.q.GetAutopilot(ctx, util.MustParseUUID(autopilotID))
	if err != nil {
		t.Fatalf("get autopilot: %v", err)
	}
	run, err := p.q.GetAutopilotRun(ctx, util.MustParseUUID(runID))
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if err := svc.dispatchRunOnly(ctx, ap, &run, pgtype.UUID{}); err != nil {
		t.Fatalf("dispatchRunOnly: %v", err)
	}
	var taskID pgtype.UUID
	p.fx.QueryRow(t, `SELECT id FROM agent_task_queue WHERE autopilot_run_id = $1`, runID).Scan(&taskID)
	p.assertPlaced(t, taskID, team, PlacementTeam)
}

func TestPooledWakeupEnqueue(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	team := p.poolRuntime(t, "team server", "team")
	agentID := p.pooledAgent(t, "pooled wakeup agent")
	issueID := p.fx.Issue(t, "wakeup issue")

	if err := p.svc.EnqueueAppDecisionRun(ctx, util.MustParseUUID(issueID), util.MustParseUUID(agentID),
		util.MustParseUUID(p.userID), util.MustParseUUID(issueID), "decided"); err != nil {
		t.Fatalf("EnqueueAppDecisionRun: %v", err)
	}
	var taskID pgtype.UUID
	p.fx.QueryRow(t, `SELECT id FROM agent_task_queue WHERE agent_id = $1 AND issue_id = $2`, agentID, issueID).Scan(&taskID)
	p.assertPlaced(t, taskID, team, PlacementTeam)
}

func TestPooledDocCommentEnqueue(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	team := p.poolRuntime(t, "team server", "team")
	agentID := p.pooledAgent(t, "pooled doc agent")
	docID := p.fx.Insert(t, "doc", testutil.Cols{
		"workspace_id": p.workspaceID, "title": "pooled doc",
		"created_by_type": "member", "created_by_id": p.userID,
		"updated_by_type": "member", "updated_by_id": p.userID,
	})
	commentID := p.fx.Insert(t, "doc_comment", testutil.Cols{
		"workspace_id": p.workspaceID, "doc_id": docID,
		"author_type": "member", "author_id": p.userID, "content": "@agent review this",
	})
	doc, err := p.q.GetDoc(ctx, db.GetDocParams{ID: util.MustParseUUID(docID), WorkspaceID: util.MustParseUUID(p.workspaceID)})
	if err != nil {
		t.Fatalf("load doc: %v", err)
	}
	comment, err := p.q.GetDocComment(ctx, db.GetDocCommentParams{ID: util.MustParseUUID(commentID), DocID: util.MustParseUUID(docID), WorkspaceID: util.MustParseUUID(p.workspaceID)})
	if err != nil {
		t.Fatalf("load doc comment: %v", err)
	}

	task, merged, err := p.svc.EnqueueDocCommentTask(ctx, p.agentRow(t, agentID), doc, comment)
	if err != nil || merged {
		t.Fatalf("EnqueueDocCommentTask: merged=%v err=%v", merged, err)
	}
	p.assertPlaced(t, task.ID, team, PlacementTeam)
}

func TestPooledRetryReplaces(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	dead := p.poolRuntime(t, "dead server", "dead", testutil.Cols{"status": "offline"})
	alive := p.poolRuntime(t, "alive server", "alive")
	agentID := p.pooledAgent(t, "pooled retry agent")
	issueID := p.fx.Issue(t, "retry issue")
	parentID := p.fx.Task(t, agentID, testutil.Cols{
		"runtime_id": dead, "issue_id": issueID, "status": "failed",
		"failure_reason": "runtime_offline", "session_id": "dead-session",
		"attempt": 1, "max_attempts": 2,
		"first_dispatched_at": testutil.Raw("now() - interval '5 minutes'"),
	})
	parent, err := p.q.GetAgentTask(ctx, util.MustParseUUID(parentID))
	if err != nil {
		t.Fatalf("load parent: %v", err)
	}

	child, err := p.svc.MaybeRetryFailedTask(ctx, parent)
	if err != nil {
		t.Fatalf("MaybeRetryFailedTask: %v", err)
	}
	if child == nil {
		t.Fatal("no retry created")
	}
	p.assertPlaced(t, child.ID, alive, PlacementTeam)
	if child.SessionID.Valid {
		t.Errorf("retry kept session %q from the dead runtime", child.SessionID.String)
	}
}

func TestPooledWorkflowHandoffReturnsToHomeRuntime(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	x := p.poolRuntime(t, "machine x", "x", testutil.Cols{"daemon_max_concurrent_tasks": 1})
	y := p.poolRuntime(t, "machine y", "y")
	agentA := p.pooledAgent(t, "pooled agent a")
	agentB := p.pooledAgent(t, "pooled agent b")
	issueID := p.fx.Issue(t, "handoff issue")
	p.fx.Task(t, agentA, testutil.Cols{
		"runtime_id": x, "issue_id": issueID, "status": "completed",
		"first_dispatched_at": testutil.Raw("now() - interval '1 hour'"),
	})
	p.fx.Task(t, agentB, testutil.Cols{
		"runtime_id": y, "issue_id": issueID, "status": "completed",
		"first_dispatched_at": testutil.Raw("now() - interval '10 minutes'"),
	})
	// X is busy with someone else's run.
	other := p.pooledAgent(t, "pooled other agent")
	p.fx.Task(t, other, testutil.Cols{"runtime_id": x, "status": "running"})

	p.fx.Exec(t, `UPDATE issue SET assignee_type = 'agent', assignee_id = $1 WHERE id = $2`, agentA, issueID)
	task, err := p.svc.EnqueueTaskForIssue(ctx, p.issueRow(t, issueID))
	if err != nil {
		t.Fatalf("EnqueueTaskForIssue: %v", err)
	}
	p.assertPlaced(t, task.ID, x, PlacementHomeRuntime)
}

func TestPooledEnqueueNoMachineErrors(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	// A codex machine cannot run a claude agent.
	p.poolRuntime(t, "codex server", "codex", testutil.Cols{"provider": "codex"})
	agentID := p.pooledAgent(t, "pooled stranded agent")
	issueID := p.fx.Issue(t, "stranded issue", testutil.Cols{"assignee_type": "agent", "assignee_id": agentID})

	_, err := p.svc.EnqueueTaskForIssue(ctx, p.issueRow(t, issueID))
	if !errors.Is(err, ErrNoPoolMachine) {
		t.Fatalf("EnqueueTaskForIssue err = %v, want ErrNoPoolMachine", err)
	}
	if n := p.fx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE agent_id = $1`, agentID); n != 0 {
		t.Fatalf("%d task(s) written, want none", n)
	}
}

func TestPooledReadiness(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	agentID := p.pooledAgent(t, "pooled readiness agent")
	lookup := p.svc.runtimeLookup()

	verdict, err := AgentReadiness(ctx, lookup, p.agentRow(t, agentID))
	if err != nil {
		t.Fatalf("AgentReadiness: %v", err)
	}
	if verdict.Ready() || verdict.Reason != ReasonAgentPoolNoMachine {
		t.Fatalf("verdict = %+v, want not ready with %s", verdict, ReasonAgentPoolNoMachine)
	}

	p.poolRuntime(t, "sleeping server", "sleeping", testutil.Cols{"status": "offline"})
	verdict, err = AgentReadiness(ctx, lookup, p.agentRow(t, agentID))
	if err != nil {
		t.Fatalf("AgentReadiness: %v", err)
	}
	if !verdict.Ready() {
		t.Fatalf("verdict = %+v, want ready with one offline team machine", verdict)
	}
}
