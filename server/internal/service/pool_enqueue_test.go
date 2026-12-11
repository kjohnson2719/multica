package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// poolOriginatorOf reads the pool originator recorded on taskID's placement.
func (p *placementFixture) poolOriginatorOf(t *testing.T, taskID pgtype.UUID) string {
	t.Helper()
	var raw []byte
	p.fx.QueryRow(t, `SELECT placement FROM agent_task_queue WHERE id = $1`, util.UUIDToString(taskID)).Scan(&raw)
	if id := placementPoolOriginator(raw); id.Valid {
		return util.UUIDToString(id)
	}
	return ""
}

func TestPooledScheduledCreateIssueAutopilotIsTeamOnly(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	team := p.poolRuntime(t, "team server", "team")
	// The trigger's owner has an online personal machine, but a schedule is
	// not their direct action.
	p.personalRuntime(t, "trigger owner laptop", "laptop")
	agentID := p.pooledAgent(t, "pooled create-issue agent")
	autopilotID := p.fx.Insert(t, "autopilot", testutil.Cols{
		"workspace_id": p.workspaceID, "title": "pooled create-issue ap",
		"assignee_type": "agent", "assignee_id": agentID, "status": "active",
		"execution_mode": "create_issue", "created_by_type": "member", "created_by_id": p.userID,
	})
	triggerID := p.fx.Insert(t, "autopilot_trigger", testutil.Cols{
		"autopilot_id": autopilotID, "kind": "schedule", "enabled": true, "cron_expression": "0 * * * *",
		"published_by_type": "member", "published_by_id": p.userID,
		"created_by_type": "member", "created_by_id": p.userID,
	})
	ap, err := p.q.GetAutopilot(ctx, util.MustParseUUID(autopilotID))
	if err != nil {
		t.Fatalf("get autopilot: %v", err)
	}
	svc := NewAutopilotService(p.q, p.pool, events.New(), p.svc)
	run, err := svc.DispatchAutopilot(ctx, ap, util.MustParseUUID(triggerID), "schedule", nil)
	if err != nil || run == nil {
		t.Fatalf("DispatchAutopilot: run=%v err=%v", run, err)
	}
	var taskID pgtype.UUID
	var source pgtype.Text
	p.fx.QueryRow(t, `SELECT id, originator_source FROM agent_task_queue WHERE agent_id = $1`, agentID).Scan(&taskID, &source)
	if source.String != "trigger_owner" {
		t.Fatalf("originator_source = %q, want trigger_owner (run status %s)", source.String, run.Status)
	}
	p.assertPlaced(t, taskID, team, PlacementTeam)
	if got := p.poolOriginatorOf(t, taskID); got != "" {
		t.Errorf("pool_originator = %q, want none", got)
	}
}

func TestPooledDelegatedMentionIsTeamOnly(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	team := p.poolRuntime(t, "team server", "team")
	p.personalRuntime(t, "delegating human laptop", "laptop")
	agentID := p.pooledAgent(t, "pooled delegate")
	caller := p.pooledAgent(t, "pooled caller")
	issueID := p.fx.Issue(t, "delegated mention issue")
	// The calling agent's run was started by the fixture user; its comment
	// carries that human along, but nobody asked for this run directly.
	parentTask := p.fx.Task(t, caller, testutil.Cols{
		"runtime_id": team, "issue_id": issueID, "status": "running", "originator_user_id": p.userID, "accountable_user_id": p.userID,
	})
	commentID := p.fx.Comment(t, issueID, "@delegate take this", testutil.Cols{
		"author_type": "agent", "author_id": caller, "source_task_id": parentTask,
	})

	task, err := p.svc.EnqueueTaskForMention(ctx, p.issueRow(t, issueID), util.MustParseUUID(agentID), util.MustParseUUID(commentID), OriginNamed)
	if err != nil {
		t.Fatalf("EnqueueTaskForMention: %v", err)
	}
	if !task.OriginatorUserID.Valid || task.OriginatorSource.String == "direct_human" {
		t.Fatalf("fixture: originator=%v source=%q, want a delegated human", task.OriginatorUserID, task.OriginatorSource.String)
	}
	p.assertPlaced(t, task.ID, team, PlacementTeam)
}

func TestPooledDirectAssignAllowsPersonal(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	p.poolRuntime(t, "team server", "team")
	mine := p.personalRuntime(t, "assigner laptop", "laptop")
	agentID := p.pooledAgent(t, "pooled assignee")
	issueID := p.fx.Issue(t, "direct assign issue", testutil.Cols{"assignee_type": "agent", "assignee_id": agentID})

	task, err := p.svc.EnqueueTaskForIssueByActor(ctx, p.issueRow(t, issueID), util.MustParseUUID(p.userID))
	if err != nil {
		t.Fatalf("EnqueueTaskForIssueByActor: %v", err)
	}
	p.assertPlaced(t, task.ID, mine, PlacementPersonal)
	if got := p.poolOriginatorOf(t, task.ID); got != p.userID {
		t.Errorf("pool_originator = %q, want the assigner %s", got, p.userID)
	}
}

func TestPooledRetryOfTeamOnlyRunStaysTeamOnly(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	dead := p.poolRuntime(t, "dead server", "dead", testutil.Cols{"status": "offline"})
	alive := p.poolRuntime(t, "alive server", "alive")
	// The run's attributed human has an online machine, but the run was
	// team-only (no pool originator), so its retry must stay team-only.
	p.personalRuntime(t, "attributed human laptop", "laptop")
	agentID := p.pooledAgent(t, "pooled team-only retry agent")
	issueID := p.fx.Issue(t, "team-only retry issue")
	parentID := p.fx.Task(t, agentID, testutil.Cols{
		"runtime_id": dead, "issue_id": issueID, "status": "failed",
		"failure_reason": "runtime_offline", "attempt": 1, "max_attempts": 2,
		"originator_user_id": p.userID, "accountable_user_id": p.userID,
		"placement":           testutil.Raw(`'{"rule":"team","placed_at":"2026-12-11T00:00:00Z"}'::jsonb`),
		"first_dispatched_at": testutil.Raw("now() - interval '5 minutes'"),
	})
	parent, err := p.q.GetAgentTask(ctx, util.MustParseUUID(parentID))
	if err != nil {
		t.Fatalf("load parent: %v", err)
	}
	child, err := p.svc.MaybeRetryFailedTask(ctx, parent)
	if err != nil || child == nil {
		t.Fatalf("MaybeRetryFailedTask: child=%v err=%v", child, err)
	}
	p.assertPlaced(t, child.ID, alive, PlacementTeam)
}

func TestPooledAssignAdmissionCountsAssignersMachine(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	// The member's own machine is the only one that can run the agent.
	mine := p.personalRuntime(t, "assigner laptop", "laptop")
	agentID := p.pooledAgent(t, "pooled assigned on create")
	issueID := p.fx.Issue(t, "assigned on create", testutil.Cols{"assignee_type": "agent", "assignee_id": agentID})

	// The member created the issue with this assignee: Create passes the
	// member creator through as the acting human.
	issues := NewIssueService(p.q, p.pool, events.New(), nil, p.svc)
	taskID := issues.maybeEnqueueOnAssign(ctx, p.issueRow(t, issueID), "member", p.userID, time.Time{})
	if !taskID.Valid {
		t.Fatal("assignment was refused; the assigner's own machine is eligible")
	}
	p.assertPlaced(t, taskID, mine, PlacementPersonal)
	if got := p.poolOriginatorOf(t, taskID); got != p.userID {
		t.Errorf("pool_originator = %q, want the creating member %s", got, p.userID)
	}
}

func TestPooledActorlessEnqueueOnMemberIssueIsTeamOnly(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	team := p.poolRuntime(t, "team server", "team")
	// The issue's creator has an online personal machine, but nobody acted:
	// the run is attributed to the creator only as a fallback.
	p.personalRuntime(t, "creator laptop", "laptop")
	agentID := p.pooledAgent(t, "pooled actorless agent")
	issueID := p.fx.Issue(t, "actorless issue", testutil.Cols{"assignee_type": "agent", "assignee_id": agentID})

	task, err := p.svc.EnqueueTaskForIssue(ctx, p.issueRow(t, issueID))
	if err != nil {
		t.Fatalf("EnqueueTaskForIssue: %v", err)
	}
	if task.OriginatorUserID != util.MustParseUUID(p.userID) || task.OriginatorSource.String != "direct_human" {
		t.Fatalf("fixture: originator=%v source=%q, want the creator fallback", task.OriginatorUserID, task.OriginatorSource.String)
	}
	p.assertPlaced(t, task.ID, team, PlacementTeam)
	if got := p.poolOriginatorOf(t, task.ID); got != "" {
		t.Errorf("pool_originator = %q, want none", got)
	}
}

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

// Assigning a pooled agent in a project whose local directory exists only on
// machines outside the pool is refused at admission with its own reason, not
// accepted and then stranded at enqueue.
func TestPooledReadinessLocalDirectoryOutsidePool(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	p.poolRuntime(t, "pool server", "inpool")
	outsideDaemon := fmt.Sprintf("outside-%d", p.suffix)
	p.poolRuntime(t, "machine outside the pool", "outside", testutil.Cols{"pool_role": "none"})
	agentID := p.pooledAgent(t, "pooled local dir readiness agent")
	projectID := p.fx.Project(t, "outside dir project")
	p.fx.Insert(t, "project_resource", testutil.Cols{
		"project_id":    projectID,
		"workspace_id":  p.workspaceID,
		"resource_type": "local_directory",
		"resource_ref":  testutil.Raw(fmt.Sprintf(`'{"local_path":"/tmp/x","daemon_id":"%s"}'::jsonb`, outsideDaemon)),
		"position":      0,
	})
	issueID := p.fx.Issue(t, "outside dir issue", testutil.Cols{
		"project_id": projectID, "assignee_type": "agent", "assignee_id": agentID,
	})
	lookup := p.svc.runtimeLookup()

	verdict, ok := agentAssigneeVerdict(ctx, lookup, p.issueRow(t, issueID), util.MustParseUUID(p.userID))
	if ok || verdict.Reason != ReasonAgentPoolNoLocalDirectoryMachine {
		t.Fatalf("assign admission ok=%v verdict=%+v, want refused with %s", ok, verdict, ReasonAgentPoolNoLocalDirectoryMachine)
	}
	// Outside an issue there is no project directory to honour.
	if v, err := AgentReadiness(ctx, lookup, p.agentRow(t, agentID)); err != nil || !v.Ready() {
		t.Fatalf("readiness without an issue = %+v, %v; want ready", v, err)
	}
	// A pool machine holding the directory makes it admissible.
	p.fx.Exec(t, `UPDATE agent_runtime SET pool_role = 'team' WHERE daemon_id = $1`, outsideDaemon)
	if verdict, ok := agentAssigneeVerdict(ctx, lookup, p.issueRow(t, issueID), util.MustParseUUID(p.userID)); !ok {
		t.Fatalf("with the directory's machine in the pool: verdict %+v, want admitted", verdict)
	}
}

// A reassign merge that re-attributes a queued pooled run moves its pool
// originator with the attribution; a direct-assign merge (no trigger comment)
// and a bound agent's run keep their placement.
func TestMergeReassignedCommentsMovesPoolOriginator(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	other := p.otherMember(t, "reassign-merge-other")
	team := p.poolRuntime(t, "team server", "team")
	agentID := p.pooledAgent(t, "pooled reassign target")
	issueID := p.fx.Issue(t, "reassign merge issue")
	comment := p.fx.Comment(t, issueID, "please take over")
	taskID := p.pooledTask(t, agentID, team, other, testutil.Cols{"issue_id": issueID})

	merge := func(agentID string, trigger, poolOriginator pgtype.UUID) {
		t.Helper()
		// Thread-scoped: the merge targets the task of the trigger's thread.
		p.fx.Exec(t, `UPDATE agent_task_queue SET comment_thread_id = $2 WHERE agent_id = $1 AND status = 'queued'`, agentID, trigger)
		t.Helper()
		if _, err := p.q.MergeReassignedCommentsIntoQueuedTask(ctx, db.MergeReassignedCommentsIntoQueuedTaskParams{
			IssueID: util.MustParseUUID(issueID), AgentID: util.MustParseUUID(agentID),
			NewTriggerCommentID: trigger, NewOriginatorUserID: util.MustParseUUID(p.userID),
			NewAccountableUserID: util.MustParseUUID(p.userID),
			NewOriginatorSource:  pgtype.Text{String: "direct_human", Valid: true},
			NewPoolOriginator:    poolOriginator,
		}); err != nil {
			t.Fatalf("MergeReassignedCommentsIntoQueuedTask: %v", err)
		}
	}
	// Direct-assign merge: nothing re-attributed, pool originator kept.
	merge(agentID, pgtype.UUID{}, util.MustParseUUID(p.userID))
	if got := p.poolOriginatorOf(t, util.MustParseUUID(taskID)); got != other {
		t.Fatalf("pool_originator after direct-assign merge = %q, want unchanged %s", got, other)
	}
	merge(agentID, util.MustParseUUID(comment), util.MustParseUUID(p.userID))
	if got := p.poolOriginatorOf(t, util.MustParseUUID(taskID)); got != p.userID {
		t.Fatalf("pool_originator = %q, want the new originator %s", got, p.userID)
	}
	var rule string
	p.fx.QueryRow(t, `SELECT placement->>'rule' FROM agent_task_queue WHERE id = $1`, taskID).Scan(&rule)
	if rule != string(PlacementPersonal) {
		t.Fatalf("placement rule = %q, want the other placement fields kept", rule)
	}
	// Not a direct human action: team servers only.
	comment2 := p.fx.Comment(t, issueID, "and again")
	merge(agentID, util.MustParseUUID(comment2), pgtype.UUID{})
	if got := p.poolOriginatorOf(t, util.MustParseUUID(taskID)); got != "" {
		t.Fatalf("pool_originator = %q, want none", got)
	}

	// A bound agent's run keeps a NULL placement.
	boundRT := p.fx.Runtime(t, "bound runtime")
	boundAgent := p.fx.Agent(t, "bound reassign target", boundRT)
	boundTask := p.fx.Task(t, boundAgent, testutil.Cols{"runtime_id": boundRT, "issue_id": issueID})
	merge(boundAgent, util.MustParseUUID(comment2), util.MustParseUUID(p.userID))
	var isNull bool
	p.fx.QueryRow(t, `SELECT placement IS NULL FROM agent_task_queue WHERE id = $1`, boundTask).Scan(&isNull)
	if !isNull {
		t.Fatal("bound task gained a placement")
	}
}
