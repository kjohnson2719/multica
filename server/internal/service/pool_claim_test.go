package service

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/events"
	obsmetrics "github.com/multica-ai/multica/server/internal/metrics"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// withMetrics wires real business metrics into the fixture's service so a test
// can read the claim outcome claimTask recorded.
func (p *placementFixture) withMetrics() *obsmetrics.BusinessMetrics {
	m := obsmetrics.NewBusinessMetrics()
	p.svc.Metrics = m
	return m
}

// pooledTask queues a task for agentID on runtimeID. A non-empty
// poolOriginator is recorded in the placement JSON the way enqueue records it.
func (p *placementFixture) pooledTask(t *testing.T, agentID, runtimeID, poolOriginator string, over ...testutil.Cols) string {
	t.Helper()
	cols := testutil.Cols{
		"runtime_id": runtimeID,
		"issue_id":   p.fx.Issue(t, fmt.Sprintf("pooled claim %d", p.suffix)),
		"status":     "queued",
		"placement":  testutil.Raw(`'{"rule":"team"}'::jsonb`),
	}
	if poolOriginator != "" {
		cols["placement"] = testutil.Raw(fmt.Sprintf(`'{"rule":"personal","pool_originator":"%s"}'::jsonb`, poolOriginator))
	}
	for _, o := range over {
		for k, v := range o {
			cols[k] = v
		}
	}
	return p.fx.Task(t, agentID, cols)
}

func (p *placementFixture) taskStatus(t *testing.T, taskID string) string {
	t.Helper()
	var status string
	p.fx.QueryRow(t, `SELECT status FROM agent_task_queue WHERE id = $1`, taskID).Scan(&status)
	return status
}

func (p *placementFixture) otherMember(t *testing.T, name string) string {
	t.Helper()
	bootstrap := testutil.New(p.pool, "", "")
	id := bootstrap.User(t, name, fmt.Sprintf("%s-%d@example.com", name, p.suffix))
	p.fx.Member(t, p.workspaceID, id, "member")
	return id
}

func candidateIDs(rows []db.AgentTaskQueue) map[string]bool {
	out := make(map[string]bool, len(rows))
	for _, r := range rows {
		out[util.UUIDToString(r.ID)] = true
	}
	return out
}

func TestPooledClaimOnEligibleTeamRuntime(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	team := p.poolRuntime(t, "team server", "team")
	agentID := p.pooledAgent(t, "pooled claim agent")
	issueID := p.fx.Issue(t, "pooled claim issue", testutil.Cols{"assignee_type": "agent", "assignee_id": agentID})

	// Enqueue through the service so the task carries real placement.
	task, err := p.svc.EnqueueTaskForIssue(ctx, p.issueRow(t, issueID))
	if err != nil {
		t.Fatalf("EnqueueTaskForIssue: %v", err)
	}
	if util.UUIDToString(task.RuntimeID) != team {
		t.Fatalf("task placed on %s, want team %s", util.UUIDToString(task.RuntimeID), team)
	}

	single, err := p.q.ListQueuedClaimCandidatesByRuntime(ctx, util.MustParseUUID(team))
	if err != nil {
		t.Fatalf("list candidates: %v", err)
	}
	batch, err := p.q.ListQueuedClaimCandidatesByRuntimes(ctx, []pgtype.UUID{util.MustParseUUID(team)})
	if err != nil {
		t.Fatalf("list batch candidates: %v", err)
	}
	taskID := util.UUIDToString(task.ID)
	if !candidateIDs(single)[taskID] || !candidateIDs(batch)[taskID] {
		t.Fatalf("pooled task missing from candidates (single=%v batch=%v)", candidateIDs(single)[taskID], candidateIDs(batch)[taskID])
	}

	claimed, err := p.svc.ClaimTaskForRuntime(ctx, util.MustParseUUID(team))
	if err != nil {
		t.Fatalf("ClaimTaskForRuntime: %v", err)
	}
	if claimed == nil || claimed.ID != task.ID {
		t.Fatalf("claimed %+v, want pooled task %s", claimed, taskID)
	}
	if claimed.Status != "dispatched" {
		t.Fatalf("claimed status = %q, want dispatched", claimed.Status)
	}
}

func TestPooledClaimOnPersonalRuntimeNeedsPoolOriginator(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	other := p.otherMember(t, "pool-other")
	// The laptop is private and owned by the fixture user; the pooled agent is
	// owned by someone else, so only pool eligibility can admit it.
	laptop := p.personalRuntime(t, "my laptop", "laptop")
	agentID := p.fx.Agent(t, "pooled personal agent", "", testutil.Cols{
		"placement_mode": "pooled", "pool_provider": "claude", "owner_id": other, "max_concurrent_tasks": 5,
	})
	mine := p.pooledTask(t, agentID, laptop, p.userID)
	scheduled := p.pooledTask(t, agentID, laptop, "")
	theirs := p.pooledTask(t, agentID, laptop, other)

	rows, err := p.q.ListQueuedClaimCandidatesByRuntime(ctx, util.MustParseUUID(laptop))
	if err != nil {
		t.Fatalf("list candidates: %v", err)
	}
	got := candidateIDs(rows)
	if !got[mine] || got[scheduled] || got[theirs] {
		t.Fatalf("candidates mine=%v scheduled=%v theirs=%v, want only the owner's own run", got[mine], got[scheduled], got[theirs])
	}

	first, err := p.svc.claimTask(ctx, util.MustParseUUID(agentID), util.MustParseUUID(laptop), claimScope{claimPath: claimPathRuntime})
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if first == nil || util.UUIDToString(first.ID) != mine {
		t.Fatalf("claimed %+v, want the owner's own run %s", first, mine)
	}
	second, err := p.svc.claimTask(ctx, util.MustParseUUID(agentID), util.MustParseUUID(laptop), claimScope{claimPath: claimPathRuntime})
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	if second != nil {
		t.Fatalf("second claim took %s; a run without the laptop owner as pool originator must not run there", util.UUIDToString(second.ID))
	}
	if p.taskStatus(t, scheduled) != "queued" || p.taskStatus(t, theirs) != "queued" {
		t.Fatal("ineligible personal-machine tasks must stay queued")
	}
}

func TestPooledClaimRejectedAfterPoolRoleNone(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	m := p.withMetrics()
	team := p.poolRuntime(t, "team server", "team")
	agentID := p.pooledAgent(t, "pooled role agent")
	issueID := p.fx.Issue(t, "pooled role issue", testutil.Cols{"assignee_type": "agent", "assignee_id": agentID})
	task, err := p.svc.EnqueueTaskForIssue(ctx, p.issueRow(t, issueID))
	if err != nil {
		t.Fatalf("EnqueueTaskForIssue: %v", err)
	}
	p.fx.Exec(t, `UPDATE agent_runtime SET pool_role = 'none' WHERE id = $1`, team)

	claimed, err := p.svc.claimTask(ctx, util.MustParseUUID(agentID), util.MustParseUUID(team), claimScope{claimPath: claimPathRuntime, candidates: 1})
	if err != nil {
		t.Fatalf("claimTask: %v", err)
	}
	if claimed != nil {
		t.Fatalf("claimed %s on a runtime that left the pool", util.UUIDToString(claimed.ID))
	}
	if got := claimDecisionCount(t, m, claimPathRuntime, claimOutcomePoolIneligible, claimReasonPoolIneligible); got != 1 {
		t.Fatalf("claim_decision_total{runtime,pool_ineligible} = %v, want 1", got)
	}
	if got := p.taskStatus(t, util.UUIDToString(task.ID)); got != "queued" {
		t.Fatalf("task status = %q, want queued", got)
	}
	rows, err := p.q.ListQueuedClaimCandidatesByRuntime(ctx, util.MustParseUUID(team))
	if err != nil {
		t.Fatalf("list candidates: %v", err)
	}
	if candidateIDs(rows)[util.UUIDToString(task.ID)] {
		t.Fatal("a runtime that left the pool still lists the pooled task as a claim candidate")
	}
}

func TestPooledClaimOnPreviouslyBoundRuntime(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	team := p.poolRuntime(t, "old bound runtime", "bound")
	agentID := p.fx.Agent(t, "switching agent", team, testutil.Cols{"max_concurrent_tasks": 5})
	// Queued while bound: no placement JSON.
	taskID := p.fx.Task(t, agentID, testutil.Cols{"runtime_id": team, "issue_id": p.fx.Issue(t, "bound-era work")})
	p.fx.Exec(t, `UPDATE agent SET placement_mode = 'pooled', pool_provider = 'claude', runtime_id = NULL WHERE id = $1`, agentID)

	claimed, err := p.svc.ClaimTaskForRuntime(ctx, util.MustParseUUID(team))
	if err != nil {
		t.Fatalf("ClaimTaskForRuntime: %v", err)
	}
	if claimed == nil || util.UUIDToString(claimed.ID) != taskID {
		t.Fatalf("claimed %+v, want bound-era task %s on the (team) old runtime", claimed, taskID)
	}
}

func TestPooledConcurrencyCapIsPerMachine(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	m := p.withMetrics()
	m1 := p.poolRuntime(t, "machine one", "m1")
	m2 := p.poolRuntime(t, "machine two", "m2")
	agentID := p.fx.Agent(t, "pooled cap agent", "", testutil.Cols{
		"placement_mode": "pooled", "pool_provider": "claude", "max_concurrent_tasks": 1,
	})
	p.pooledTask(t, agentID, m1, "", testutil.Cols{"status": "running", "dispatched_at": testutil.Raw("now()"), "started_at": testutil.Raw("now()")})
	onM1 := p.pooledTask(t, agentID, m1, "")
	onM2 := p.pooledTask(t, agentID, m2, "")

	claimed, err := p.svc.claimTask(ctx, util.MustParseUUID(agentID), util.MustParseUUID(m1), claimScope{claimPath: claimPathRuntime, candidates: 1})
	if err != nil {
		t.Fatalf("claim on m1: %v", err)
	}
	if claimed != nil {
		t.Fatalf("m1 claimed %s while the agent already runs a task there", util.UUIDToString(claimed.ID))
	}
	if got := claimDecisionCount(t, m, claimPathRuntime, claimOutcomeNoCapacity, claimReasonAgentConcurrencyCap); got != 1 {
		t.Fatalf("claim_decision_total{runtime,no_capacity} = %v, want 1", got)
	}

	// Machine three: the claiming runtime itself is idle, but a sibling runtime
	// on the SAME daemon (another tool) holds this agent's active task. The
	// agent is not pool-eligible on the codex sibling, so placement could never
	// put it there; the row is constructed directly to prove the cap counts
	// the whole machine (daemon_id), not just the claiming runtime.
	m3 := p.poolRuntime(t, "machine three claude", "m3")
	m3Sibling := p.poolRuntime(t, "machine three codex", "m3", testutil.Cols{"provider": "codex"})
	p.pooledTask(t, agentID, m3Sibling, "", testutil.Cols{"status": "running", "dispatched_at": testutil.Raw("now()"), "started_at": testutil.Raw("now()")})
	onM3 := p.pooledTask(t, agentID, m3, "")

	claimed, err = p.svc.claimTask(ctx, util.MustParseUUID(agentID), util.MustParseUUID(m3), claimScope{claimPath: claimPathRuntime, candidates: 1})
	if err != nil {
		t.Fatalf("claim on m3: %v", err)
	}
	if claimed != nil {
		t.Fatalf("m3 claimed %s while the agent already runs a task on a sibling runtime of the same machine", util.UUIDToString(claimed.ID))
	}
	if got := claimDecisionCount(t, m, claimPathRuntime, claimOutcomeNoCapacity, claimReasonAgentConcurrencyCap); got != 2 {
		t.Fatalf("claim_decision_total{runtime,no_capacity} = %v, want 2", got)
	}

	claimed, err = p.svc.claimTask(ctx, util.MustParseUUID(agentID), util.MustParseUUID(m2), claimScope{claimPath: claimPathRuntime, candidates: 1})
	if err != nil {
		t.Fatalf("claim on m2: %v", err)
	}
	if claimed == nil || util.UUIDToString(claimed.ID) != onM2 {
		t.Fatalf("m2 claimed %+v, want %s (the cap is per machine)", claimed, onM2)
	}
	if got := p.taskStatus(t, onM1); got != "queued" {
		t.Fatalf("m1 task status = %q, want queued", got)
	}
	if got := p.taskStatus(t, onM3); got != "queued" {
		t.Fatalf("m3 task status = %q, want queued", got)
	}
}

func TestPooledReclaimStaleDispatched(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	other := p.otherMember(t, "pool-reclaim-other")
	team := p.poolRuntime(t, "team server", "team")
	laptop := p.personalRuntime(t, "my laptop", "laptop")
	// Owned by someone else: the bound owner fence would refuse the private
	// laptop, pool eligibility admits it.
	agentID := p.fx.Agent(t, "pooled reclaim agent", "", testutil.Cols{
		"placement_mode": "pooled", "pool_provider": "claude", "owner_id": other, "max_concurrent_tasks": 5,
	})
	stale := testutil.Cols{
		"status":                   "dispatched",
		"dispatched_at":            testutil.Raw("now() - interval '10 minutes'"),
		"prepare_lease_expires_at": testutil.Raw("now() - interval '1 minute'"),
	}
	onTeam := p.pooledTask(t, agentID, team, "", stale)
	onLaptop := p.pooledTask(t, agentID, laptop, p.userID, stale)
	notMine := p.pooledTask(t, agentID, laptop, "", stale)

	resetStale := func() {
		p.fx.Exec(t, `UPDATE agent_task_queue SET dispatched_at = now() - interval '10 minutes', prepare_lease_expires_at = now() - interval '1 minute' WHERE id = ANY($1::uuid[])`,
			[]string{onTeam, onLaptop, notMine})
	}

	for _, rt := range []struct{ runtime, want string }{{team, onTeam}, {laptop, onLaptop}} {
		got, err := p.q.ReclaimStaleDispatchedTaskForRuntime(ctx, db.ReclaimStaleDispatchedTaskForRuntimeParams{
			RuntimeID: util.MustParseUUID(rt.runtime), PrepareLeaseSecs: 60, ClaimRecoverySecs: 30,
			DeliveryWindowSecs: DispatchDeliveryWindow.Seconds(),
		})
		if err != nil {
			t.Fatalf("singular reclaim on %s: %v", rt.runtime, err)
		}
		if util.UUIDToString(got.ID) != rt.want {
			t.Fatalf("singular reclaim = %s, want %s", util.UUIDToString(got.ID), rt.want)
		}
	}
	// The laptop's other row has no pool originator: nothing left to reclaim.
	if _, err := p.q.ReclaimStaleDispatchedTaskForRuntime(ctx, db.ReclaimStaleDispatchedTaskForRuntimeParams{
		RuntimeID: util.MustParseUUID(laptop), PrepareLeaseSecs: 60, ClaimRecoverySecs: 30,
		DeliveryWindowSecs: DispatchDeliveryWindow.Seconds(),
	}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("second laptop reclaim err = %v, want no rows (team-only run on a personal machine)", err)
	}

	resetStale()
	batch, err := p.q.ReclaimStaleDispatchedTasksForRuntimes(ctx, db.ReclaimStaleDispatchedTasksForRuntimesParams{
		RuntimeIds: []pgtype.UUID{util.MustParseUUID(team), util.MustParseUUID(laptop)}, PrepareLeaseSecs: 60,
		ClaimRecoverySecs: 30, DeliveryWindowSecs: DispatchDeliveryWindow.Seconds(), MaxTasks: 10,
	})
	if err != nil {
		t.Fatalf("batch reclaim: %v", err)
	}
	if got := candidateIDs(batch); len(got) != 2 || !got[onTeam] || !got[onLaptop] {
		t.Fatalf("batch reclaimed %v, want exactly %s and %s", got, onTeam, onLaptop)
	}

	recovered, err := p.q.RecoverUndeliveredDispatchedTasks(ctx, db.RecoverUndeliveredDispatchedTasksParams{
		RuntimeIds: []pgtype.UUID{util.MustParseUUID(team), util.MustParseUUID(laptop)}, HeldTaskIds: []pgtype.UUID{},
		DeliveryWindowSecs: DispatchDeliveryWindow.Seconds(), MaxTasks: 10, PrepareLeaseSecs: 60,
	})
	if err != nil {
		t.Fatalf("recover undelivered: %v", err)
	}
	if got := candidateIDs(recovered); len(got) != 2 || !got[onTeam] || !got[onLaptop] {
		t.Fatalf("recovered %v, want exactly %s and %s", got, onTeam, onLaptop)
	}

	// A runtime that left the pool stops redelivering.
	p.fx.Exec(t, `UPDATE agent_runtime SET pool_role = 'none' WHERE id = $1`, team)
	resetStale()
	if _, err := p.q.ReclaimStaleDispatchedTaskForRuntime(ctx, db.ReclaimStaleDispatchedTaskForRuntimeParams{
		RuntimeID: util.MustParseUUID(team), PrepareLeaseSecs: 60, ClaimRecoverySecs: 30,
		DeliveryWindowSecs: DispatchDeliveryWindow.Seconds(),
	}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("reclaim after pool_role none err = %v, want no rows", err)
	}
}

// A pooled agent carrying a stale runtime_id (it should be NULL) must not get
// claims, reclaims or redelivery on that runtime through the binding arm of
// the fences: only pool eligibility admits a pooled agent's task.
func TestPooledStaleBindingCannotClaimIneligibleRuntime(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	// Ineligible for the agent: it is in no pool.
	stale := p.poolRuntime(t, "stale binding runtime", "stale", testutil.Cols{"pool_role": "none", "visibility": "public"})
	agentID := p.fx.Agent(t, "pooled stale binding agent", "", testutil.Cols{
		"placement_mode": "pooled", "pool_provider": "claude", "max_concurrent_tasks": 5,
	})
	p.fx.Exec(t, `UPDATE agent SET runtime_id = $2 WHERE id = $1`, agentID, stale)
	queued := p.pooledTask(t, agentID, stale, "")
	dispatched := p.pooledTask(t, agentID, stale, "", testutil.Cols{
		"status":                   "dispatched",
		"dispatched_at":            testutil.Raw("now() - interval '10 minutes'"),
		"prepare_lease_expires_at": testutil.Raw("now() - interval '1 minute'"),
	})
	staleUUID := util.MustParseUUID(stale)

	single, err := p.q.ListQueuedClaimCandidatesByRuntime(ctx, staleUUID)
	if err != nil {
		t.Fatalf("list candidates: %v", err)
	}
	batch, err := p.q.ListQueuedClaimCandidatesByRuntimes(ctx, []pgtype.UUID{staleUUID})
	if err != nil {
		t.Fatalf("list batch candidates: %v", err)
	}
	if candidateIDs(single)[queued] || candidateIDs(batch)[queued] {
		t.Fatal("a stale binding made an ineligible runtime a claim candidate")
	}
	claimed, err := p.svc.claimTask(ctx, util.MustParseUUID(agentID), staleUUID, claimScope{claimPath: claimPathRuntime})
	if err != nil {
		t.Fatalf("claimTask: %v", err)
	}
	if claimed != nil {
		t.Fatalf("claimed %s on an ineligible runtime through a stale binding", util.UUIDToString(claimed.ID))
	}
	if _, err := p.q.ClaimAgentTask(ctx, db.ClaimAgentTaskParams{AgentID: util.MustParseUUID(agentID), RuntimeID: staleUUID, PrepareLeaseSecs: 60}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("ClaimAgentTask err = %v, want no rows", err)
	}
	if _, err := p.q.ReclaimStaleDispatchedTaskForRuntime(ctx, db.ReclaimStaleDispatchedTaskForRuntimeParams{
		RuntimeID: staleUUID, PrepareLeaseSecs: 60, ClaimRecoverySecs: 30, DeliveryWindowSecs: DispatchDeliveryWindow.Seconds(),
	}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("singular reclaim err = %v, want no rows", err)
	}
	reclaimed, err := p.q.ReclaimStaleDispatchedTasksForRuntimes(ctx, db.ReclaimStaleDispatchedTasksForRuntimesParams{
		RuntimeIds: []pgtype.UUID{staleUUID}, PrepareLeaseSecs: 60, ClaimRecoverySecs: 30,
		DeliveryWindowSecs: DispatchDeliveryWindow.Seconds(), MaxTasks: 10,
	})
	if err != nil || candidateIDs(reclaimed)[dispatched] {
		t.Fatalf("batch reclaim = %v, %v; want the stale-binding task excluded", candidateIDs(reclaimed), err)
	}
	recovered, err := p.q.RecoverUndeliveredDispatchedTasks(ctx, db.RecoverUndeliveredDispatchedTasksParams{
		RuntimeIds: []pgtype.UUID{staleUUID}, HeldTaskIds: []pgtype.UUID{},
		DeliveryWindowSecs: DispatchDeliveryWindow.Seconds(), MaxTasks: 10, PrepareLeaseSecs: 60,
	})
	if err != nil || candidateIDs(recovered)[dispatched] {
		t.Fatalf("recover undelivered = %v, %v; want the stale-binding task excluded", candidateIDs(recovered), err)
	}
}

// TestBoundClaimFenceUnchanged replays the bound-agent cases of
// runtime_claim_access_test.go against every fence this change touched, and
// asserts the outcomes are exactly the pre-pool ones.
func TestBoundClaimFenceUnchanged(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name            string
		visibility      string
		sameOwner       bool
		matchingBinding bool
		ownerlessAgent  bool
		wantClaim       bool
		wantReclaim     bool
	}{
		{name: "private runtime foreign agent", visibility: "private", matchingBinding: true, wantClaim: true, wantReclaim: false},
		{name: "private runtime owner agent", visibility: "private", sameOwner: true, matchingBinding: true, wantClaim: true, wantReclaim: true},
		{name: "private runtime ownerless agent", visibility: "private", sameOwner: true, matchingBinding: true, ownerlessAgent: true, wantClaim: true, wantReclaim: true},
		{name: "public runtime foreign agent", visibility: "public", matchingBinding: true, wantClaim: true, wantReclaim: true},
		{name: "task runtime must match agent binding", visibility: "public", matchingBinding: false, wantClaim: false, wantReclaim: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			queued := newRuntimeClaimAccessFixture(t, tt.visibility, tt.sameOwner, tt.matchingBinding, "queued")
			dispatched := newRuntimeClaimAccessFixture(t, tt.visibility, tt.sameOwner, tt.matchingBinding, "dispatched")
			if tt.ownerlessAgent {
				for _, f := range []runtimeClaimAccessFixture{queued, dispatched} {
					if _, err := f.pool.Exec(ctx, `UPDATE agent SET owner_id = NULL WHERE id = $1`, f.agentID); err != nil {
						t.Fatalf("clear agent owner: %v", err)
					}
				}
			}
			// Make the runtimes pool-shaped (team, local, daemon) so that the
			// new pooled branch would admit them if it leaked to bound agents.
			for _, f := range []runtimeClaimAccessFixture{queued, dispatched} {
				if _, err := f.pool.Exec(ctx, `UPDATE agent_runtime SET pool_role = 'team', runtime_mode = 'local', provider = 'claude', daemon_id = 'bound-fence-' || id::text WHERE workspace_id = (SELECT workspace_id FROM agent WHERE id = $1)`, f.agentID); err != nil {
					t.Fatalf("shape runtimes: %v", err)
				}
			}
			q := db.New(queued.pool)

			single, err := q.ListQueuedClaimCandidatesByRuntime(ctx, queued.runtimeID)
			if err != nil {
				t.Fatalf("list single: %v", err)
			}
			batch, err := q.ListQueuedClaimCandidatesByRuntimes(ctx, []pgtype.UUID{queued.runtimeID})
			if err != nil {
				t.Fatalf("list batch: %v", err)
			}
			if candidateIDs(single)[queued.taskID] != tt.wantClaim || candidateIDs(batch)[queued.taskID] != tt.wantClaim {
				t.Fatalf("candidates single=%v batch=%v, want %v", candidateIDs(single)[queued.taskID], candidateIDs(batch)[queued.taskID], tt.wantClaim)
			}
			svc := NewTaskService(q, queued.pool, nil, events.New())
			claimed, err := svc.claimTask(ctx, queued.agentID, queued.runtimeID, claimScope{claimPath: claimPathRuntime})
			if err != nil {
				t.Fatalf("claimTask: %v", err)
			}
			if (claimed != nil) != tt.wantClaim {
				t.Fatalf("claimTask claimed=%v, want %v", claimed != nil, tt.wantClaim)
			}

			_, err = q.ReclaimStaleDispatchedTaskForRuntime(ctx, db.ReclaimStaleDispatchedTaskForRuntimeParams{
				RuntimeID: dispatched.runtimeID, PrepareLeaseSecs: 60, ClaimRecoverySecs: 30,
				DeliveryWindowSecs: DispatchDeliveryWindow.Seconds(),
			})
			if gotReclaim := err == nil; gotReclaim != tt.wantReclaim || (err != nil && !errors.Is(err, pgx.ErrNoRows)) {
				t.Fatalf("singular reclaim err = %v, want reclaim=%v", err, tt.wantReclaim)
			}
			if _, err := dispatched.pool.Exec(ctx, `UPDATE agent_task_queue SET dispatched_at = now() - interval '10 minutes', prepare_lease_expires_at = now() - interval '1 minute' WHERE id = $1`, dispatched.taskID); err != nil {
				t.Fatalf("reset stale: %v", err)
			}
			reclaimed, err := q.ReclaimStaleDispatchedTasksForRuntimes(ctx, db.ReclaimStaleDispatchedTasksForRuntimesParams{
				RuntimeIds: []pgtype.UUID{dispatched.runtimeID}, PrepareLeaseSecs: 60, ClaimRecoverySecs: 30,
				DeliveryWindowSecs: DispatchDeliveryWindow.Seconds(), MaxTasks: 10,
			})
			if err != nil {
				t.Fatalf("batch reclaim: %v", err)
			}
			if candidateIDs(reclaimed)[dispatched.taskID] != tt.wantReclaim {
				t.Fatalf("batch reclaim = %v, want %v", candidateIDs(reclaimed)[dispatched.taskID], tt.wantReclaim)
			}
			recovered, err := q.RecoverUndeliveredDispatchedTasks(ctx, db.RecoverUndeliveredDispatchedTasksParams{
				RuntimeIds: []pgtype.UUID{dispatched.runtimeID}, HeldTaskIds: []pgtype.UUID{},
				DeliveryWindowSecs: DispatchDeliveryWindow.Seconds(), MaxTasks: 10, PrepareLeaseSecs: 60,
			})
			if err != nil {
				t.Fatalf("recover undelivered: %v", err)
			}
			if candidateIDs(recovered)[dispatched.taskID] != tt.wantReclaim {
				t.Fatalf("recover undelivered = %v, want %v", candidateIDs(recovered)[dispatched.taskID], tt.wantReclaim)
			}
		})
	}
}
