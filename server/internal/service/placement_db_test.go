package service

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type placementFixture struct {
	pool        *pgxpool.Pool
	q           *db.Queries
	fx          *testutil.Fixture
	svc         *TaskService
	workspaceID string
	userID      string
	suffix      int64
}

func newPlacementFixture(t *testing.T) *placementFixture {
	t.Helper()
	pool := newResolveOriginatorPool(t)
	bootstrap := testutil.New(pool, "", "")
	suffix := time.Now().UnixNano()
	userID := bootstrap.User(t, "placement-owner", fmt.Sprintf("placement-owner-%d@example.com", suffix))
	workspaceID := bootstrap.Workspace(t, "placement", fmt.Sprintf("placement-%d", suffix))
	fx := testutil.New(pool, workspaceID, userID)
	fx.Member(t, workspaceID, userID, "owner")
	q := db.New(pool)
	return &placementFixture{
		pool: pool, q: q, fx: fx, workspaceID: workspaceID, userID: userID, suffix: suffix,
		svc: NewTaskService(q, pool, nil, events.New()),
	}
}

// poolRuntime inserts a local team runtime on the given daemon.
func (p *placementFixture) poolRuntime(t *testing.T, name, daemon string, over ...testutil.Cols) string {
	t.Helper()
	cols := testutil.Cols{
		"runtime_mode": "local",
		"provider":     "claude",
		"daemon_id":    fmt.Sprintf("%s-%d", daemon, p.suffix),
		"pool_role":    "team",
	}
	for _, o := range over {
		for k, v := range o {
			cols[k] = v
		}
	}
	return p.fx.Runtime(t, name, cols)
}

func (p *placementFixture) pooledAgent(t *testing.T, name string) string {
	t.Helper()
	return p.fx.Agent(t, name, "", testutil.Cols{"placement_mode": "pooled", "pool_provider": "claude"})
}

func (p *placementFixture) agentRow(t *testing.T, agentID string) db.Agent {
	t.Helper()
	agent, err := p.q.GetAgent(context.Background(), util.MustParseUUID(agentID))
	if err != nil {
		t.Fatalf("load agent: %v", err)
	}
	return agent
}

func TestPoolCandidateLoadIsPerMachine(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	rtA := p.poolRuntime(t, "machine-1 claude", "m1")
	// Same machine, different tool: not eligible for the agent, but its tasks
	// share machine-1's capacity.
	rtB := p.poolRuntime(t, "machine-1 codex", "m1", testutil.Cols{"provider": "codex"})
	rtC := p.poolRuntime(t, "machine-2 claude", "m2", testutil.Cols{"daemon_max_concurrent_tasks": 8})
	agentID := p.pooledAgent(t, "pooled load agent")
	p.fx.Task(t, agentID, testutil.Cols{"runtime_id": rtA, "status": "running"})
	p.fx.Task(t, agentID, testutil.Cols{"runtime_id": rtB, "status": "dispatched"})
	p.fx.Task(t, agentID, testutil.Cols{"runtime_id": rtB, "status": "queued"})
	p.fx.Task(t, agentID, testutil.Cols{"runtime_id": rtB, "status": "completed"})

	// The same daemon in ANOTHER workspace also loads the machine.
	bootstrap := testutil.New(p.pool, "", "")
	otherWS := bootstrap.Workspace(t, "placement other", fmt.Sprintf("placement-other-%d", p.suffix))
	otherFx := testutil.New(p.pool, otherWS, p.userID)
	otherRT := otherFx.Runtime(t, "machine-1 elsewhere", testutil.Cols{
		"runtime_mode": "local", "provider": "claude", "daemon_id": fmt.Sprintf("m1-%d", p.suffix),
	})
	otherAgent := otherFx.Agent(t, "other ws agent", otherRT)
	otherFx.Task(t, otherAgent, testutil.Cols{"runtime_id": otherRT, "status": "waiting_local_directory"})

	rows, err := p.q.ListPoolCandidateRuntimes(ctx, db.ListPoolCandidateRuntimesParams{AgentID: util.MustParseUUID(agentID)})
	if err != nil {
		t.Fatalf("ListPoolCandidateRuntimes: %v", err)
	}
	byRuntime := map[string]db.ListPoolCandidateRuntimesRow{}
	for _, r := range rows {
		byRuntime[util.UUIDToString(r.RuntimeID)] = r
	}
	if len(byRuntime) != 2 {
		t.Fatalf("got %d candidates, want 2 (the codex runtime is not eligible)", len(byRuntime))
	}
	a := byRuntime[rtA]
	if a.MachineActive != 3 || a.MachineQueued != 1 || a.MachineCapacity != 20 {
		t.Errorf("machine-1: active=%d queued=%d capacity=%d, want 3/1/20 (load spans runtimes and workspaces; NULL daemon_max_concurrent_tasks defaults to 20)",
			a.MachineActive, a.MachineQueued, a.MachineCapacity)
	}
	c := byRuntime[rtC]
	if c.MachineActive != 0 || c.MachineQueued != 0 || c.MachineCapacity != 8 {
		t.Errorf("machine-2: active=%d queued=%d capacity=%d, want 0/0/8 (reported capacity used)",
			c.MachineActive, c.MachineQueued, c.MachineCapacity)
	}
}

func TestResolveEnqueueRuntimeBoundUnchanged(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	rt := p.fx.Runtime(t, "bound runtime")
	agentID := p.fx.Agent(t, "bound agent", rt)
	agent := p.agentRow(t, agentID)

	got, decision, err := p.svc.ResolveEnqueueRuntime(ctx, p.q, agent, PlacementScope{})
	if err != nil {
		t.Fatalf("ResolveEnqueueRuntime: %v", err)
	}
	if decision != nil {
		t.Fatalf("decision = %+v, want nil for a bound agent", decision)
	}
	if util.UUIDToString(got) != rt {
		t.Fatalf("runtime = %s, want %s", util.UUIDToString(got), rt)
	}
	if !AgentHasExecutionTarget(agent) {
		t.Fatal("bound agent must have an execution target")
	}
}

func TestPlacePooledTaskReturnsHomeRuntime(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	p.poolRuntime(t, "idle machine", "idle")
	home := p.poolRuntime(t, "home machine", "home")
	agentID := p.pooledAgent(t, "pooled home agent")
	issueID := p.fx.Issue(t, "home runtime issue")
	p.fx.Task(t, agentID, testutil.Cols{
		"runtime_id": home, "issue_id": issueID, "status": "completed",
		"first_dispatched_at": testutil.Raw("now() - interval '1 hour'"),
	})
	agent := p.agentRow(t, agentID)
	if !AgentHasExecutionTarget(agent) {
		t.Fatal("pooled agent must have an execution target")
	}

	scope := PlacementScope{IssueID: util.MustParseUUID(issueID)}
	d, err := p.svc.placePooledTask(ctx, p.q, agent, scope)
	if err != nil {
		t.Fatalf("placePooledTask: %v", err)
	}
	if util.UUIDToString(d.RuntimeID) != home || d.Rule != PlacementHomeRuntime {
		t.Fatalf("got %s/%s, want home %s", util.UUIDToString(d.RuntimeID), d.Rule, home)
	}

	scope.FreshSession = true
	d, err = p.svc.placePooledTask(ctx, p.q, agent, scope)
	if err != nil {
		t.Fatalf("placePooledTask fresh: %v", err)
	}
	if d.Rule == PlacementHomeRuntime {
		t.Fatalf("fresh session must not reuse the home runtime, got %+v", d)
	}
}

func TestPlacePooledTaskChatFallsBackToSessionRuntime(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	p.poolRuntime(t, "other machine", "other")
	sessionRuntime := p.poolRuntime(t, "session machine", "session")
	agentID := p.pooledAgent(t, "pooled chat agent")
	chatID := p.fx.ChatSession(t, agentID, testutil.Cols{"runtime_id": sessionRuntime})

	d, err := p.svc.placePooledTask(ctx, p.q, p.agentRow(t, agentID), PlacementScope{ChatSessionID: util.MustParseUUID(chatID)})
	if err != nil {
		t.Fatalf("placePooledTask: %v", err)
	}
	if util.UUIDToString(d.RuntimeID) != sessionRuntime || d.Rule != PlacementHomeRuntime {
		t.Fatalf("got %s/%s, want session runtime %s", util.UUIDToString(d.RuntimeID), d.Rule, sessionRuntime)
	}
}

func TestPlacePooledTaskProjectLocalDirectoryRestricts(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	p.poolRuntime(t, "no dir", "nodir")
	withDirDaemon := fmt.Sprintf("withdir-%d", p.suffix)
	withDir := p.poolRuntime(t, "with dir", "withdir")
	agentID := p.pooledAgent(t, "pooled local dir agent")
	projectID := p.fx.Project(t, "local dir project")
	p.fx.Insert(t, "project_resource", testutil.Cols{
		"project_id":    projectID,
		"workspace_id":  p.workspaceID,
		"resource_type": "local_directory",
		"resource_ref":  testutil.Raw(fmt.Sprintf(`'{"local_path":"/tmp/x","daemon_id":"%s"}'::jsonb`, withDirDaemon)),
		"position":      0,
	})
	issueID := p.fx.Issue(t, "local dir issue", testutil.Cols{"project_id": projectID})

	ids, err := p.q.ListIssueProjectLocalDirectoryDaemonIDs(ctx, util.MustParseUUID(issueID))
	if err != nil || len(ids) != 1 || ids[0] != withDirDaemon {
		t.Fatalf("local directory daemon ids = %v, %v; want [%s]", ids, err, withDirDaemon)
	}

	d, err := p.svc.placePooledTask(ctx, p.q, p.agentRow(t, agentID), PlacementScope{IssueID: util.MustParseUUID(issueID)})
	if err != nil {
		t.Fatalf("placePooledTask: %v", err)
	}
	if util.UUIDToString(d.RuntimeID) != withDir {
		t.Fatalf("got %s, want the machine holding the local directory %s", util.UUIDToString(d.RuntimeID), withDir)
	}

	// An issue without a project is unrestricted.
	plain := p.fx.Issue(t, "no project issue")
	none, err := p.q.ListIssueProjectLocalDirectoryDaemonIDs(ctx, util.MustParseUUID(plain))
	if err != nil || len(none) != 0 {
		t.Fatalf("no-project issue daemon ids = %v, %v; want none", none, err)
	}
}

// The agent is at its per-machine cap on A, the issue's machine and the less
// loaded one by ratio; a claim there would refuse the run, so it goes to B.
func TestPlacePooledTaskSkipsMachineWhereAgentIsAtCap(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	a := p.poolRuntime(t, "machine a", "capa")
	b := p.poolRuntime(t, "machine b", "capb", testutil.Cols{"daemon_max_concurrent_tasks": 2})
	agentID := p.fx.Agent(t, "pooled cap placement", "", testutil.Cols{
		"placement_mode": "pooled", "pool_provider": "claude", "max_concurrent_tasks": 1,
	})
	other := p.pooledAgent(t, "pooled cap other")
	issueID := p.fx.Issue(t, "cap placement issue")
	// The issue last ran on A (another agent's run, so A is not this agent's
	// home runtime).
	p.fx.Task(t, other, testutil.Cols{"runtime_id": a, "issue_id": issueID, "status": "completed",
		"first_dispatched_at": testutil.Raw("now() - interval '1 hour'")})
	// The agent runs on A: load 1/20. B runs someone else's task: load 1/2.
	p.fx.Task(t, agentID, testutil.Cols{"runtime_id": a, "status": "running"})
	p.fx.Task(t, other, testutil.Cols{"runtime_id": b, "status": "running"})

	d, err := p.svc.placePooledTask(ctx, p.q, p.agentRow(t, agentID), PlacementScope{IssueID: util.MustParseUUID(issueID)})
	if err != nil {
		t.Fatalf("placePooledTask: %v", err)
	}
	if util.UUIDToString(d.RuntimeID) != b || d.Rule != PlacementTeam {
		t.Fatalf("placed on %s/%s, want machine b %s (team): the agent is at its cap on a %s", util.UUIDToString(d.RuntimeID), d.Rule, b, a)
	}
}

func TestChoosePlacementCapsMatchClaim(t *testing.T) {
	rt := func(n int) pgtype.UUID {
		return util.MustParseUUID(fmt.Sprintf("00000000-0000-0000-0000-%012d", n))
	}
	lowLoad := PoolCandidate{RuntimeID: rt(1), DaemonID: "low", PoolRole: "team", Online: true, MachineCapacity: 20}
	highLoad := PoolCandidate{RuntimeID: rt(2), DaemonID: "high", PoolRole: "team", Online: true, MachineActive: 1, MachineCapacity: 2}
	place := func(in PlacementInput) PlacementDecision {
		t.Helper()
		d, err := choosePlacement(in)
		if err != nil {
			t.Fatalf("choosePlacement: %v", err)
		}
		return d
	}

	// Baseline: the lower load ratio wins.
	if d := place(PlacementInput{Candidates: []PoolCandidate{lowLoad, highLoad}, AgentCapacity: 1}); d.RuntimeID != lowLoad.RuntimeID {
		t.Fatalf("baseline chose %s, want the low-load machine", util.UUIDToString(d.RuntimeID))
	}
	// The agent at its per-machine cap on the low-load machine.
	agentCapped := lowLoad
	agentCapped.AgentMachineActive = 1
	if d := place(PlacementInput{Candidates: []PoolCandidate{agentCapped, highLoad}, AgentCapacity: 1}); d.RuntimeID != highLoad.RuntimeID {
		t.Fatalf("agent at cap: chose %s, want the other machine", util.UUIDToString(d.RuntimeID))
	}
	// The low-load runtime at its own max_concurrent_tasks.
	runtimeCapped := lowLoad
	runtimeCapped.RuntimeActive, runtimeCapped.RuntimeCapacity = 2, 2
	if d := place(PlacementInput{Candidates: []PoolCandidate{runtimeCapped, highLoad}, AgentCapacity: 5}); d.RuntimeID != highLoad.RuntimeID {
		t.Fatalf("runtime at cap: chose %s, want the other machine", util.UUIDToString(d.RuntimeID))
	}
	// Every machine full for the agent: fall back to the least loaded.
	fullHigh := highLoad
	fullHigh.MachineActive = 2
	if d := place(PlacementInput{Candidates: []PoolCandidate{agentCapped, fullHigh}, AgentCapacity: 1}); d.RuntimeID != agentCapped.RuntimeID {
		t.Fatalf("all full: chose %s, want the least loaded", util.UUIDToString(d.RuntimeID))
	}
	// The issue machine counts queued work: active+queued at capacity skips it.
	issue := PoolCandidate{RuntimeID: rt(3), DaemonID: "issue", PoolRole: "team", Online: true, MachineActive: 1, MachineQueued: 1, MachineCapacity: 2}
	if d := place(PlacementInput{Candidates: []PoolCandidate{issue, lowLoad}, IssueDaemonID: "issue", AgentCapacity: 5}); d.Rule == PlacementIssueMachine {
		t.Fatal("issue machine with active+queued at capacity was chosen by the issue rule")
	}
	issue.MachineQueued = 0
	if d := place(PlacementInput{Candidates: []PoolCandidate{issue, lowLoad}, IssueDaemonID: "issue", AgentCapacity: 5}); d.Rule != PlacementIssueMachine {
		t.Fatalf("issue machine with a free slot: rule %s, want issue_machine", d.Rule)
	}
	// ... and not when the agent is at its cap there.
	issue.AgentMachineActive = 5
	if d := place(PlacementInput{Candidates: []PoolCandidate{issue, lowLoad}, IssueDaemonID: "issue", AgentCapacity: 5}); d.Rule == PlacementIssueMachine {
		t.Fatal("issue machine chosen while the agent is at its cap there")
	}
	// RequireFreeSlot (a busy move) skips machines full for the agent.
	if _, err := choosePlacement(PlacementInput{Candidates: []PoolCandidate{agentCapped}, AgentCapacity: 1, RequireFreeSlot: true}); err != ErrNoPoolMachine {
		t.Fatalf("RequireFreeSlot with the agent at cap: err = %v, want ErrNoPoolMachine", err)
	}
}

// A retry whose parent failed for another reason while its runtime is offline
// now leaves that machine (fresh session) instead of pinning to the dead home.
func TestPlaceRetryLeavesOfflineParentRuntime(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	dead := p.poolRuntime(t, "dead home", "deadhome", offlineSince(5*time.Minute))
	alive := p.poolRuntime(t, "alive server", "alivesrv")
	agentID := p.pooledAgent(t, "pooled offline-parent retry agent")
	issueID := p.fx.Issue(t, "offline parent retry issue")
	parentID := p.fx.Task(t, agentID, testutil.Cols{
		"runtime_id": dead, "issue_id": issueID, "status": "failed", "failure_reason": "timeout",
		"first_dispatched_at": testutil.Raw("now() - interval '10 minutes'"),
	})
	parent, err := p.q.GetAgentTask(ctx, util.MustParseUUID(parentID))
	if err != nil {
		t.Fatalf("load parent: %v", err)
	}
	runtimeID, d, err := p.svc.placeRetryTask(ctx, p.q, parent, "timeout")
	if err != nil || d == nil {
		t.Fatalf("placeRetryTask: %v, %v", d, err)
	}
	if util.UUIDToString(runtimeID) != alive || d.Rule == PlacementHomeRuntime {
		t.Fatalf("retry placed on %s/%s, want %s away from the offline home %s", util.UUIDToString(runtimeID), d.Rule, alive, dead)
	}

	// With the parent's runtime online, the home runtime still wins.
	p.fx.Exec(t, `UPDATE agent_runtime SET status = 'online', last_seen_at = now() WHERE id = $1`, dead)
	runtimeID, d, err = p.svc.placeRetryTask(ctx, p.q, parent, "timeout")
	if err != nil || util.UUIDToString(runtimeID) != dead || d.Rule != PlacementHomeRuntime {
		t.Fatalf("online parent runtime: placed %s/%v (%v), want home %s", util.UUIDToString(runtimeID), d, err, dead)
	}
}

// With nothing online, a run parks on an offline machine it may use: a team
// runtime, never another member's personal machine, even one seen more
// recently.
func TestPooledParkingNeverUsesOtherUsersPersonalMachine(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	other := p.otherMember(t, "parking-other")
	team := p.poolRuntime(t, "offline team server", "parkteam", offlineSince(time.Hour))
	theirs := p.poolRuntime(t, "their offline laptop", "parktheirs", testutil.Cols{
		"pool_role": "personal", "owner_id": other, "status": "offline",
		"last_seen_at": testutil.Raw("now() - interval '1 minute'"),
	})
	agentID := p.pooledAgent(t, "pooled parking agent")
	issueID := p.fx.Issue(t, "parking issue", testutil.Cols{"assignee_type": "agent", "assignee_id": agentID})

	task, err := p.svc.EnqueueTaskForIssueByActor(ctx, p.issueRow(t, issueID), util.MustParseUUID(p.userID))
	if err != nil {
		t.Fatalf("EnqueueTaskForIssueByActor: %v", err)
	}
	if got := util.UUIDToString(task.RuntimeID); got == theirs {
		t.Fatalf("run parked on another member's personal machine %s", theirs)
	}
	p.assertPlaced(t, task.ID, team, PlacementParked)
}

func TestRecordPlacement(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	rt := p.poolRuntime(t, "machine", "rec")
	agentID := p.pooledAgent(t, "pooled record agent")
	taskID := p.fx.Task(t, agentID, testutil.Cols{"runtime_id": rt})
	taskUUID := util.MustParseUUID(taskID)

	if err := p.svc.RecordPlacement(ctx, p.q, taskUUID, nil); err != nil {
		t.Fatalf("RecordPlacement(nil): %v", err)
	}
	var isNull bool
	p.fx.QueryRow(t, `SELECT placement IS NULL FROM agent_task_queue WHERE id = $1`, taskID).Scan(&isNull)
	if !isNull {
		t.Fatal("nil decision must leave placement untouched")
	}

	if err := p.svc.RecordPlacement(ctx, p.q, taskUUID, &PlacementDecision{RuntimeID: util.MustParseUUID(rt), Rule: PlacementTeam}); err != nil {
		t.Fatalf("RecordPlacement: %v", err)
	}
	var raw []byte
	p.fx.QueryRow(t, `SELECT placement FROM agent_task_queue WHERE id = $1`, taskID).Scan(&raw)
	var got TaskPlacement
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("decode placement %s: %v", raw, err)
	}
	if got.Rule != PlacementTeam || got.PlacedAt.IsZero() {
		t.Fatalf("placement = %+v", got)
	}
}
