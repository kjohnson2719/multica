package service

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// ---- pure rebalanceAction tests ----

var rebalanceNow = time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

func onlineCandidate(rule PlacementRule) RebalanceCandidate {
	return RebalanceCandidate{
		Status:          "queued",
		RuntimePoolRole: "team",
		Placement:       TaskPlacement{Rule: rule, PlacedAt: rebalanceNow},
		QueuedSince:     rebalanceNow,
		RuntimeOnline:   true,
		RuntimeLastSeen: rebalanceNow,
		StillEligible:   true,
	}
}

func offlineFor(rule PlacementRule, d time.Duration) RebalanceCandidate {
	c := onlineCandidate(rule)
	c.RuntimeOnline = false
	c.RuntimeLastSeen = rebalanceNow.Add(-d)
	return c
}

func busyFor(rule PlacementRule, waited time.Duration) RebalanceCandidate {
	c := onlineCandidate(rule)
	c.QueuedSince = rebalanceNow.Add(-waited)
	c.Placement.PlacedAt = c.QueuedSince
	c.FullForAgent = true
	c.FreeTeamCapacityElsewhere = true
	return c
}

func assertAction(t *testing.T, c RebalanceCandidate, wantMove bool, wantReason string) {
	t.Helper()
	move, reason, exclude := rebalanceAction(c, rebalanceNow)
	if move != wantMove || reason != wantReason {
		t.Fatalf("rebalanceAction = (%v, %q), want (%v, %q)", move, reason, wantMove, wantReason)
	}
	// An ineligible move may land on another runtime of the same machine;
	// every other move leaves the machine.
	if wantExclude := move && reason != rebalanceReasonIneligible; exclude != wantExclude {
		t.Fatalf("a %q move excludes the current daemon = %v, want %v", reason, exclude, wantExclude)
	}
}

func TestRebalanceActionHomeWaitsUnderTenMinutes(t *testing.T) {
	assertAction(t, offlineFor(PlacementHomeRuntime, 9*time.Minute+59*time.Second), false, "")
	assertAction(t, offlineFor(PlacementHomeRuntime, 2*time.Minute), false, "")
}

func TestRebalanceActionHomeMovesAfterTenMinutes(t *testing.T) {
	assertAction(t, offlineFor(PlacementHomeRuntime, 10*time.Minute), true, "home_offline")
	assertAction(t, offlineFor(PlacementHomeRuntime, time.Hour), true, "home_offline")
}

func TestRebalanceActionPersonalOffline60s(t *testing.T) {
	assertAction(t, offlineFor(PlacementPersonal, 59*time.Second), false, "")
	assertAction(t, offlineFor(PlacementPersonal, 60*time.Second), true, "offline")
	// Team and parked placements share the short grace.
	assertAction(t, offlineFor(PlacementTeam, 59*time.Second), false, "")
	assertAction(t, offlineFor(PlacementTeam, 60*time.Second), true, "offline")
	assertAction(t, offlineFor(PlacementParked, 60*time.Second), true, "offline")
}

func TestRebalanceActionTeamBusyMoves(t *testing.T) {
	assertAction(t, busyFor(PlacementTeam, 60*time.Second), true, "busy")
	assertAction(t, busyFor(PlacementTeam, 59*time.Second), false, "")

	noRoom := busyFor(PlacementTeam, 5*time.Minute)
	noRoom.FreeTeamCapacityElsewhere = false
	assertAction(t, noRoom, false, "")

	notFull := busyFor(PlacementTeam, 5*time.Minute)
	notFull.FullForAgent = false
	assertAction(t, notFull, false, "")

	// A deferred task never moves for busyness.
	deferred := busyFor(PlacementTeam, 5*time.Minute)
	deferred.Status = "deferred"
	assertAction(t, deferred, false, "")
}

func TestRebalanceActionIssueMachineBusyMovesOnTeamRuntime(t *testing.T) {
	assertAction(t, busyFor(PlacementIssueMachine, 60*time.Second), true, "busy")
	personal := busyFor(PlacementIssueMachine, time.Hour)
	personal.RuntimePoolRole = "personal"
	assertAction(t, personal, false, "")
}

func TestRebalanceActionHomeNeverMovesForBusy(t *testing.T) {
	assertAction(t, busyFor(PlacementHomeRuntime, time.Hour), false, "")
}

func TestRebalanceActionPersonalNeverMovesForBusy(t *testing.T) {
	assertAction(t, busyFor(PlacementPersonal, time.Hour), false, "")
}

func TestRebalanceActionIneligibleMovesImmediately(t *testing.T) {
	c := onlineCandidate(PlacementHomeRuntime)
	c.StillEligible = false
	assertAction(t, c, true, "ineligible")

	off := offlineFor(PlacementPersonal, time.Second)
	off.StillEligible = false
	assertAction(t, off, true, "ineligible")
}

func TestRebalanceRequiresTransactions(t *testing.T) {
	svc := &TaskService{}
	if _, err := svc.RebalancePooledQueue(context.Background(), time.Now(), 10); err == nil {
		t.Fatal("RebalancePooledQueue without a TxStarter must refuse")
	}
	if _, err := svc.RelocatePooledQueuedTasks(context.Background(), nil, "test"); err == nil {
		t.Fatal("RelocatePooledQueuedTasks without a TxStarter must refuse")
	}
}

// ---- DB tests ----

func (p *placementFixture) workspaceUUID() pgtype.UUID {
	return util.MustParseUUID(p.workspaceID)
}

// rebalance runs one rebalance round scoped to the fixture's workspace, so the
// test never moves (or waits behind) other tests' rows in the shared database.
func (p *placementFixture) rebalance(t *testing.T) int {
	t.Helper()
	moved, err := p.svc.rebalancePooledQueue(context.Background(), time.Now(), poolRebalanceTestLimit, p.workspaceUUID())
	if err != nil {
		t.Fatalf("rebalancePooledQueue: %v", err)
	}
	return moved
}

const poolRebalanceTestLimit = 200

type taskPlacementRow struct {
	runtimeID string
	status    string
	placement TaskPlacement
	raw       []byte
}

func (p *placementFixture) taskPlacement(t *testing.T, taskID string) taskPlacementRow {
	t.Helper()
	var runtimeID pgtype.UUID
	var out taskPlacementRow
	p.fx.QueryRow(t, `SELECT runtime_id, status, placement FROM agent_task_queue WHERE id = $1`, taskID).
		Scan(&runtimeID, &out.status, &out.raw)
	out.runtimeID = util.UUIDToString(runtimeID)
	if len(out.raw) > 0 {
		if err := json.Unmarshal(out.raw, &out.placement); err != nil {
			t.Fatalf("decode placement %s: %v", out.raw, err)
		}
	}
	return out
}

func placementJSON(rule PlacementRule, placedAt time.Time, poolOriginator string) testutil.Cols {
	body := fmt.Sprintf(`{"rule":%q,"placed_at":%q`, rule, placedAt.UTC().Format(time.RFC3339Nano))
	if poolOriginator != "" {
		body += fmt.Sprintf(`,"pool_originator":%q`, poolOriginator)
	}
	body += "}"
	return testutil.Cols{"placement": testutil.Raw(fmt.Sprintf("'%s'::jsonb", body))}
}

func offlineSince(d time.Duration) testutil.Cols {
	return testutil.Cols{
		"status":       "offline",
		"last_seen_at": testutil.Raw(fmt.Sprintf("now() - interval '%d seconds'", int(d.Seconds()))),
	}
}

func assertMoved(t *testing.T, got taskPlacementRow, wantRuntime, from, reason string) {
	t.Helper()
	if got.runtimeID != wantRuntime {
		t.Fatalf("task runtime = %s, want %s", got.runtimeID, wantRuntime)
	}
	if got.status != "queued" {
		t.Fatalf("moved task status = %q, want queued", got.status)
	}
	if got.placement.MovedFrom != from || got.placement.MoveReason != reason {
		t.Fatalf("placement moved_from=%q move_reason=%q, want %q/%q (raw %s)",
			got.placement.MovedFrom, got.placement.MoveReason, from, reason, got.raw)
	}
	if got.placement.PlacedAt.IsZero() || time.Since(got.placement.PlacedAt) > time.Minute {
		t.Fatalf("placement placed_at = %v, want the move time", got.placement.PlacedAt)
	}
}

func TestRebalanceMovesIneligibleQueuedTask(t *testing.T) {
	p := newPlacementFixture(t)
	leaving := p.poolRuntime(t, "leaving server", "leaving")
	staying := p.poolRuntime(t, "staying server", "staying")
	agentID := p.pooledAgent(t, "rebalance ineligible agent")
	taskID := p.pooledTask(t, agentID, leaving, "", placementJSON(PlacementTeam, time.Now(), ""))
	// A healthy queued task on the staying server must not move.
	healthy := p.pooledTask(t, agentID, staying, "", placementJSON(PlacementTeam, time.Now(), ""))

	if got := p.rebalance(t); got != 0 {
		t.Fatalf("moved %d tasks while every runtime was eligible, want 0", got)
	}

	p.fx.Exec(t, `UPDATE agent_runtime SET pool_role = 'none' WHERE id = $1`, leaving)
	if got := p.rebalance(t); got != 1 {
		t.Fatalf("moved %d tasks, want 1", got)
	}
	moved := p.taskPlacement(t, taskID)
	assertMoved(t, moved, staying, leaving, "ineligible")
	if moved.placement.Rule != PlacementTeam {
		t.Fatalf("new rule = %s, want team", moved.placement.Rule)
	}
	if h := p.taskPlacement(t, healthy); h.runtimeID != staying || h.placement.MovedFrom != "" {
		t.Fatalf("healthy task changed: %+v", h)
	}
}

func TestRebalanceMovesLegacyNullPlacementTask(t *testing.T) {
	p := newPlacementFixture(t)
	gone := p.poolRuntime(t, "gone server", "gone", offlineSince(5*time.Minute))
	live := p.poolRuntime(t, "live server", "live")
	agentID := p.pooledAgent(t, "rebalance legacy agent")
	// Queued before the agent switched to pooled: no placement JSON.
	taskID := p.fx.Task(t, agentID, testutil.Cols{"runtime_id": gone, "issue_id": p.fx.Issue(t, "legacy work")})

	if got := p.rebalance(t); got != 1 {
		t.Fatalf("moved %d tasks, want 1", got)
	}
	moved := p.taskPlacement(t, taskID)
	assertMoved(t, moved, live, gone, "offline")
	if moved.placement.PoolOriginator != "" {
		t.Fatalf("legacy task gained pool originator %q, want none", moved.placement.PoolOriginator)
	}
}

func TestRebalanceHomeOfflineGrace(t *testing.T) {
	p := newPlacementFixture(t)
	home := p.poolRuntime(t, "home server", "home", offlineSince(5*time.Minute))
	other := p.poolRuntime(t, "other server", "other")
	agentID := p.pooledAgent(t, "rebalance home agent")
	taskID := p.pooledTask(t, agentID, home, "", placementJSON(PlacementHomeRuntime, time.Now().Add(-time.Hour), ""))

	if got := p.rebalance(t); got != 0 {
		t.Fatalf("moved %d tasks off a home runtime offline for 5 minutes, want 0", got)
	}
	if got := p.taskPlacement(t, taskID); got.runtimeID != home {
		t.Fatalf("home task moved to %s before the 10-minute grace", got.runtimeID)
	}

	p.fx.Exec(t, `UPDATE agent_runtime SET last_seen_at = now() - interval '11 minutes' WHERE id = $1`, home)
	if got := p.rebalance(t); got != 1 {
		t.Fatalf("moved %d tasks, want 1", got)
	}
	assertMoved(t, p.taskPlacement(t, taskID), other, home, "home_offline")
}

func TestRebalanceMovesBusyTeamTask(t *testing.T) {
	p := newPlacementFixture(t)
	full := p.poolRuntime(t, "full server", "full", testutil.Cols{"daemon_max_concurrent_tasks": 1})
	idle := p.poolRuntime(t, "idle server", "idle")
	agentID := p.pooledAgent(t, "rebalance busy agent")
	p.fx.Task(t, agentID, testutil.Cols{"runtime_id": full, "status": "running", "issue_id": p.fx.Issue(t, "running work")})
	waited := time.Now().Add(-2 * time.Minute)
	teamTask := p.pooledTask(t, agentID, full, "", placementJSON(PlacementTeam, waited, ""))
	homeTask := p.pooledTask(t, agentID, full, "", placementJSON(PlacementHomeRuntime, waited, ""))
	freshTask := p.pooledTask(t, agentID, full, "", placementJSON(PlacementTeam, time.Now(), ""))

	if got := p.rebalance(t); got != 1 {
		t.Fatalf("moved %d tasks, want 1 (only the team task that waited past the grace)", got)
	}
	assertMoved(t, p.taskPlacement(t, teamTask), idle, full, "busy")
	if got := p.taskPlacement(t, homeTask); got.runtimeID != full {
		t.Fatalf("home-runtime task moved for busyness to %s", got.runtimeID)
	}
	if got := p.taskPlacement(t, freshTask); got.runtimeID != full {
		t.Fatalf("team task moved for busyness before waiting 60s, now on %s", got.runtimeID)
	}
}

func TestRebalanceNeverMovesToOtherUsersPersonalMachine(t *testing.T) {
	p := newPlacementFixture(t)
	other := p.otherMember(t, "rebalance-other")
	down := p.poolRuntime(t, "down server", "down", offlineSince(5*time.Minute))
	theirs := p.poolRuntime(t, "their laptop", "theirs", testutil.Cols{"pool_role": "personal", "owner_id": other})
	agentID := p.pooledAgent(t, "rebalance personal agent")
	// The fixture user started this run, so only their own laptop (none here)
	// or team servers may take it.
	taskID := p.pooledTask(t, agentID, down, "", placementJSON(PlacementTeam, time.Now().Add(-time.Hour), p.userID))
	// Attributed to the laptop's owner (say, a schedule they own) but not their
	// direct action: no pool originator, so their laptop is still off limits.
	// Eligibility must read placement.pool_originator, never originator_user_id.
	unattributedCols := placementJSON(PlacementTeam, time.Now().Add(-time.Hour), "")
	unattributedCols["originator_user_id"] = other
	unattributedCols["accountable_user_id"] = other
	unattributed := p.pooledTask(t, agentID, down, "", unattributedCols)

	p.rebalance(t)
	for _, id := range []string{taskID, unattributed} {
		if got := p.taskPlacement(t, id); got.runtimeID != down {
			t.Fatalf("task %s moved to %s; another user's personal machine (%s) must never take it", id, got.runtimeID, theirs)
		}
	}

	team := p.poolRuntime(t, "team server", "team")
	if got := p.rebalance(t); got != 2 {
		t.Fatalf("moved %d tasks once a team server came online, want 2", got)
	}
	moved := p.taskPlacement(t, taskID)
	assertMoved(t, moved, team, down, "offline")
	if moved.placement.PoolOriginator != p.userID {
		t.Fatalf("pool_originator = %q after move, want preserved %q", moved.placement.PoolOriginator, p.userID)
	}
	assertMoved(t, p.taskPlacement(t, unattributed), team, down, "offline")
}

func TestRebalanceCASLosesToClaim(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	original := p.poolRuntime(t, "original server", "original")
	target := p.poolRuntime(t, "target server", "target")
	agentID := p.pooledAgent(t, "rebalance cas agent")
	taskID := p.pooledTask(t, agentID, original, "", placementJSON(PlacementTeam, time.Now(), ""))

	claimed, err := p.svc.ClaimTaskForRuntime(ctx, util.MustParseUUID(original))
	if err != nil {
		t.Fatalf("ClaimTaskForRuntime: %v", err)
	}
	if claimed == nil || util.UUIDToString(claimed.ID) != taskID {
		t.Fatalf("claimed %+v, want %s", claimed, taskID)
	}

	rows, err := p.q.MovePooledQueuedTask(ctx, db.MovePooledQueuedTaskParams{
		ID:           util.MustParseUUID(taskID),
		OldRuntimeID: util.MustParseUUID(original),
		NewRuntimeID: util.MustParseUUID(target),
		Placement:    []byte(`{"rule":"team"}`),
	})
	if err != nil {
		t.Fatalf("MovePooledQueuedTask: %v", err)
	}
	if rows != 0 {
		t.Fatalf("CAS moved %d rows of a claimed task, want 0", rows)
	}

	// The service path with a stale candidate also leaves it alone.
	movedTo, err := p.svc.movePooledQueuedTask(ctx, p.staleMove(t, taskID, agentID, original, "original"), time.Now())
	if err != nil {
		t.Fatalf("movePooledQueuedTask: %v", err)
	}
	if movedTo.Valid {
		t.Fatalf("stale move reported a move to %s", util.UUIDToString(movedTo))
	}
	got := p.taskPlacement(t, taskID)
	if got.status != "dispatched" || got.runtimeID != original {
		t.Fatalf("claimed task is %s on %s, want dispatched on %s", got.status, got.runtimeID, original)
	}
}

// staleMove builds the move the rebalancer would attempt for a team task on
// runtimeID: exclude its daemon, reason busy.
func (p *placementFixture) staleMove(t *testing.T, taskID, agentID, runtimeID, daemon string) pooledMove {
	t.Helper()
	var issueID pgtype.UUID
	p.fx.QueryRow(t, `SELECT issue_id FROM agent_task_queue WHERE id = $1`, taskID).Scan(&issueID)
	return pooledMove{
		TaskID:           util.MustParseUUID(taskID),
		AgentID:          util.MustParseUUID(agentID),
		RuntimeID:        util.MustParseUUID(runtimeID),
		IssueID:          issueID,
		Exclude:          true,
		ExcludeDaemonIDs: []string{fmt.Sprintf("%s-%d", daemon, p.suffix)},
		FreshSession:     true,
		Reason:           "busy",
	}
}

func TestRelocatePooledQueuedTasksExcludesRuntime(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	// The relocated runtime stays online and eligible: only the exclusion
	// keeps placement from choosing it again.
	source := p.poolRuntime(t, "source server", "source")
	dest := p.poolRuntime(t, "dest server", "dest")
	agentID := p.pooledAgent(t, "relocate agent")
	withOriginator := p.pooledTask(t, agentID, source, "", placementJSON(PlacementTeam, time.Now(), p.userID))
	legacy := p.fx.Task(t, agentID, testutil.Cols{"runtime_id": source, "issue_id": p.fx.Issue(t, "legacy relocate")})
	dispatched := p.pooledTask(t, agentID, source, "", testutil.Cols{"status": "dispatched"})
	onDest := p.pooledTask(t, agentID, dest, "", placementJSON(PlacementTeam, time.Now(), ""))

	moved, err := p.svc.RelocatePooledQueuedTasks(ctx, []pgtype.UUID{util.MustParseUUID(source)}, "runtime_left_pool")
	if err != nil {
		t.Fatalf("RelocatePooledQueuedTasks: %v", err)
	}
	if moved != 2 {
		t.Fatalf("moved %d tasks, want 2", moved)
	}
	got := p.taskPlacement(t, withOriginator)
	assertMoved(t, got, dest, source, "runtime_left_pool")
	if got.placement.PoolOriginator != p.userID {
		t.Fatalf("pool_originator = %q after relocate, want %q", got.placement.PoolOriginator, p.userID)
	}
	assertMoved(t, p.taskPlacement(t, legacy), dest, source, "runtime_left_pool")
	if d := p.taskPlacement(t, dispatched); d.runtimeID != source || d.status != "dispatched" {
		t.Fatalf("dispatched task changed: %+v", d)
	}
	if d := p.taskPlacement(t, onDest); d.placement.MovedFrom != "" {
		t.Fatalf("task on another runtime was touched: %+v", d)
	}

	// With no other machine left, relocation leaves the tasks in place.
	p.fx.Exec(t, `UPDATE agent_runtime SET pool_role = 'none' WHERE id = $1`, source)
	moved, err = p.svc.RelocatePooledQueuedTasks(ctx, []pgtype.UUID{util.MustParseUUID(dest)}, "runtime_deleted")
	if err != nil {
		t.Fatalf("RelocatePooledQueuedTasks (nowhere to go): %v", err)
	}
	if moved != 0 {
		t.Fatalf("moved %d tasks with no other machine, want 0", moved)
	}
	if d := p.taskPlacement(t, onDest); d.runtimeID != dest {
		t.Fatalf("task left %s with nowhere to go: now on %s", dest, d.runtimeID)
	}
}

// ---- fix round 1 ----

func TestChoosePlacementRequireFreeSlot(t *testing.T) {
	me := util.MustParseUUID("00000000-0000-0000-0000-0000000000aa")
	personal := PoolCandidate{RuntimeID: util.MustParseUUID("00000000-0000-0000-0000-000000000001"), OwnerID: me,
		DaemonID: "laptop", PoolRole: "personal", Online: true, MachineCapacity: 4}
	fullNoQueue := PoolCandidate{RuntimeID: util.MustParseUUID("00000000-0000-0000-0000-000000000002"),
		DaemonID: "full", PoolRole: "team", Online: true, MachineActive: 1, MachineCapacity: 1}
	freeWithQueue := PoolCandidate{RuntimeID: util.MustParseUUID("00000000-0000-0000-0000-000000000003"),
		DaemonID: "free", PoolRole: "team", Online: true, MachineActive: 1, MachineQueued: 4, MachineCapacity: 4}
	offlineFree := PoolCandidate{RuntimeID: util.MustParseUUID("00000000-0000-0000-0000-000000000004"),
		DaemonID: "off", PoolRole: "team", Online: false, MachineCapacity: 4}

	in := PlacementInput{
		Candidates:       []PoolCandidate{personal, fullNoQueue, freeWithQueue, offlineFree},
		OriginatorUserID: me,
		FreshSession:     true,
		RequireFreeSlot:  true,
	}
	d, err := choosePlacement(in)
	if err != nil {
		t.Fatalf("choosePlacement: %v", err)
	}
	if d.RuntimeID != freeWithQueue.RuntimeID || d.Rule != PlacementTeam {
		t.Fatalf("got %s/%s, want the team machine with a free slot", util.UUIDToString(d.RuntimeID), d.Rule)
	}

	// Without the filter the originator's laptop wins. Among team machines,
	// ordinary placement also prefers one that is not full (the full,
	// unqueued one has the lower load ratio but a claim there would refuse
	// the run).
	in.RequireFreeSlot = false
	if d, _ := choosePlacement(in); d.RuntimeID == freeWithQueue.RuntimeID {
		t.Fatal("expected ordinary placement to prefer another machine, got the free one")
	}
	in.Candidates = []PoolCandidate{fullNoQueue, freeWithQueue}
	if d, _ := choosePlacement(in); d.RuntimeID != freeWithQueue.RuntimeID {
		t.Fatalf("ordinary placement chose %s, want the machine that is not full", util.UUIDToString(d.RuntimeID))
	}

	in.RequireFreeSlot = true
	in.Candidates = []PoolCandidate{personal, fullNoQueue, offlineFree}
	if _, err := choosePlacement(in); err != ErrNoPoolMachine {
		t.Fatalf("no free team slot online: err = %v, want ErrNoPoolMachine", err)
	}
}

func TestRebalanceBusyMoveNeedsFreeSlot(t *testing.T) {
	p := newPlacementFixture(t)
	source := p.poolRuntime(t, "source server", "source", testutil.Cols{"daemon_max_concurrent_tasks": 1})
	fullNoQueue := p.poolRuntime(t, "full unqueued server", "fullnq", testutil.Cols{"daemon_max_concurrent_tasks": 1})
	freeWithQueue := p.poolRuntime(t, "free queued server", "freeq", testutil.Cols{"daemon_max_concurrent_tasks": 4})
	// A per-machine agent cap above one, so only machine capacity is in play.
	agentID := p.fx.Agent(t, "rebalance free slot agent", "", testutil.Cols{
		"placement_mode": "pooled", "pool_provider": "claude", "max_concurrent_tasks": 5,
	})
	running := func(rt string) {
		p.fx.Task(t, agentID, testutil.Cols{"runtime_id": rt, "status": "running", "issue_id": p.fx.Issue(t, "running work")})
	}
	running(source)
	running(fullNoQueue) // load 1/1 = 1.0, no free slot
	running(freeWithQueue)
	for i := 0; i < 4; i++ { // load (1+4)/4 = 1.25, three free slots
		p.pooledTask(t, agentID, freeWithQueue, "", placementJSON(PlacementTeam, time.Now(), ""))
	}
	busy := p.pooledTask(t, agentID, source, "", placementJSON(PlacementTeam, time.Now().Add(-2*time.Minute), ""))

	if got := p.rebalance(t); got != 1 {
		t.Fatalf("moved %d tasks, want 1", got)
	}
	assertMoved(t, p.taskPlacement(t, busy), freeWithQueue, source, "busy")
}

func TestRebalanceUnmovableRowsDoNotStarveMovable(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	leaving := p.poolRuntime(t, "leaving server", "leaving")
	p.poolRuntime(t, "staying server", "staying")
	agentID := p.pooledAgent(t, "rebalance fairness agent")

	// Issues of a project whose local directory lives only on the leaving
	// machine: once it leaves the pool, no machine can take these tasks.
	projectID := p.fx.Project(t, "pinned project")
	p.fx.Insert(t, "project_resource", testutil.Cols{
		"project_id":    projectID,
		"workspace_id":  p.workspaceID,
		"resource_type": "local_directory",
		"resource_ref":  testutil.Raw(fmt.Sprintf(`'{"local_path":"/tmp/x","daemon_id":"leaving-%d"}'::jsonb`, p.suffix)),
		"position":      0,
	})
	const limit = 2
	old := time.Now().Add(-time.Hour)
	var stuck []string
	for i := 0; i < limit+1; i++ {
		issue := p.fx.Issue(t, fmt.Sprintf("pinned work %d", i), testutil.Cols{"project_id": projectID})
		stuck = append(stuck, p.pooledTask(t, agentID, leaving, "", placementJSON(PlacementTeam, old, ""), testutil.Cols{"issue_id": issue}))
	}
	// Newest of all, so oldest-first ordering would always rank it last.
	movable := p.pooledTask(t, agentID, leaving, "", placementJSON(PlacementTeam, time.Now(), ""))
	p.fx.Exec(t, `UPDATE agent_runtime SET pool_role = 'none' WHERE id = $1`, leaving)

	// Every candidate is visited within ceil(candidates/limit) rounds.
	rounds := (len(stuck) + 1 + limit - 1) / limit
	for i := 0; i < rounds; i++ {
		if _, err := p.svc.rebalancePooledQueue(ctx, time.Now(), limit, p.workspaceUUID()); err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
	}
	if got := p.taskPlacement(t, movable); got.runtimeID == leaving {
		t.Fatalf("movable task still on the ineligible runtime after %d rounds of limit %d behind %d unmovable tasks", rounds, limit, len(stuck))
	}
	for _, id := range stuck {
		if got := p.taskPlacement(t, id); got.runtimeID != leaving {
			t.Fatalf("pinned task %s moved to %s", id, got.runtimeID)
		}
	}
}

// An ineligible task with no machine able to take it is marked stranded, and
// fails with agent_pool_no_machine once it has been stranded for ten minutes
// instead of waiting forever. Becoming eligible again clears the marker.
func TestRebalanceFailsIneligibleTaskWithNowhereToGo(t *testing.T) {
	p := newPlacementFixture(t)
	only := p.poolRuntime(t, "only server", "only")
	agentID := p.pooledAgent(t, "rebalance nowhere agent")
	taskID := p.pooledTask(t, agentID, only, "", placementJSON(PlacementTeam, time.Now().Add(-time.Hour), ""))
	setRole := func(role string) {
		p.fx.Exec(t, `UPDATE agent_runtime SET pool_role = $2 WHERE id = $1`, only, role)
	}
	setRole("none")

	p.rebalance(t)
	got := p.taskPlacement(t, taskID)
	if got.status != "queued" || got.runtimeID != only || got.placement.StrandedAt == nil {
		t.Fatalf("after first round: %s on %s, stranded_at %v; want queued on %s and marked stranded (raw %s)",
			got.status, got.runtimeID, got.placement.StrandedAt, only, got.raw)
	}
	firstStranded := *got.placement.StrandedAt
	p.rebalance(t)
	if got := p.taskPlacement(t, taskID); got.status != "queued" || !got.placement.StrandedAt.Equal(firstStranded) {
		t.Fatalf("under ten minutes: status %s stranded_at %v, want still queued since %v", got.status, got.placement.StrandedAt, firstStranded)
	}

	// The machine rejoins before the grace runs out: no longer stranded.
	setRole("team")
	p.rebalance(t)
	if got := p.taskPlacement(t, taskID); got.status != "queued" || got.placement.StrandedAt != nil {
		t.Fatalf("eligible again: status %s stranded_at %v, want queued and unmarked", got.status, got.placement.StrandedAt)
	}

	// Stranded again, for ten minutes: the task fails.
	setRole("none")
	p.rebalance(t)
	p.fx.Exec(t, `UPDATE agent_task_queue SET placement = placement || jsonb_build_object('stranded_at', now() - interval '11 minutes') WHERE id = $1`, taskID)
	p.rebalance(t)
	var status, reason, errText string
	p.fx.QueryRow(t, `SELECT status, COALESCE(failure_reason, ''), COALESCE(error, '') FROM agent_task_queue WHERE id = $1`, taskID).
		Scan(&status, &reason, &errText)
	if status != "failed" || reason != "agent_pool_no_machine" || errText != poolStrandedError {
		t.Fatalf("stranded 11 minutes: %s / %q / %q, want failed / agent_pool_no_machine / %q", status, reason, errText, poolStrandedError)
	}
}

// Deferred pooled runs (e.g. a retry waiting for its fire time) are moved off
// an offline machine like queued ones, keeping their status, and relocation
// picks them up too.
func TestRebalanceMovesDeferredTaskOffOfflineMachine(t *testing.T) {
	ctx := context.Background()
	p := newPlacementFixture(t)
	down := p.poolRuntime(t, "down server", "down", offlineSince(5*time.Minute))
	up := p.poolRuntime(t, "up server", "up")
	agentID := p.pooledAgent(t, "rebalance deferred agent")
	deferred := testutil.Cols{"status": "deferred", "fire_at": testutil.Raw("now() + interval '5 minutes'")}
	taskID := p.pooledTask(t, agentID, down, "", placementJSON(PlacementTeam, time.Now().Add(-time.Hour), ""), deferred)

	if got := p.rebalance(t); got != 1 {
		t.Fatalf("moved %d tasks, want 1", got)
	}
	got := p.taskPlacement(t, taskID)
	if got.runtimeID != up || got.status != "deferred" || got.placement.MoveReason != rebalanceReasonOffline || got.placement.MovedFrom != down {
		t.Fatalf("deferred task: %s on %s moved_from=%q reason=%q, want deferred on %s moved from %s (offline)",
			got.status, got.runtimeID, got.placement.MovedFrom, got.placement.MoveReason, up, down)
	}

	// Relocation (pool-role narrowing, teardown) moves deferred runs too.
	third := p.poolRuntime(t, "third server", "third")
	moved, err := p.svc.RelocatePooledQueuedTasks(ctx, []pgtype.UUID{util.MustParseUUID(up)}, PoolMoveReasonLeftPool)
	if err != nil || moved != 1 {
		t.Fatalf("RelocatePooledQueuedTasks = %d, %v; want 1", moved, err)
	}
	if got := p.taskPlacement(t, taskID); got.runtimeID != third || got.status != "deferred" {
		t.Fatalf("relocated deferred task: %s on %s, want deferred on %s", got.status, got.runtimeID, third)
	}
}

// A queued team run on a machine where its agent is at its per-machine cap
// (the machine itself has room) moves after 60s to a team machine with room.
func TestRebalanceBusyMoveWhenAgentAtMachineCap(t *testing.T) {
	p := newPlacementFixture(t)
	capped := p.poolRuntime(t, "capped server", "capped")
	roomy := p.poolRuntime(t, "roomy server", "roomy")
	agentID := p.fx.Agent(t, "rebalance agent cap", "", testutil.Cols{
		"placement_mode": "pooled", "pool_provider": "claude", "max_concurrent_tasks": 1,
	})
	p.pooledTask(t, agentID, capped, "", testutil.Cols{"status": "running", "dispatched_at": testutil.Raw("now()"), "started_at": testutil.Raw("now()")})
	waiting := p.pooledTask(t, agentID, capped, "", placementJSON(PlacementTeam, time.Now().Add(-2*time.Minute), ""))
	fresh := p.pooledTask(t, agentID, capped, "", placementJSON(PlacementTeam, time.Now(), ""))

	if got := p.rebalance(t); got != 1 {
		t.Fatalf("moved %d tasks, want 1 (the run that waited past 60s)", got)
	}
	assertMoved(t, p.taskPlacement(t, waiting), roomy, capped, rebalanceReasonBusy)
	if got := p.taskPlacement(t, fresh); got.runtimeID != capped {
		t.Fatalf("fresh run moved to %s before waiting 60s", got.runtimeID)
	}
}

// An issue-machine placement on a team runtime moves for busyness like a team
// placement.
func TestRebalanceBusyMovesIssueMachinePlacement(t *testing.T) {
	p := newPlacementFixture(t)
	full := p.poolRuntime(t, "full issue machine", "fullissue", testutil.Cols{"daemon_max_concurrent_tasks": 1})
	idle := p.poolRuntime(t, "idle server", "idle")
	agentID := p.pooledAgent(t, "rebalance issue machine agent")
	other := p.pooledAgent(t, "rebalance issue machine other")
	p.fx.Task(t, other, testutil.Cols{"runtime_id": full, "status": "running"})
	taskID := p.pooledTask(t, agentID, full, "", placementJSON(PlacementIssueMachine, time.Now().Add(-2*time.Minute), ""))

	if got := p.rebalance(t); got != 1 {
		t.Fatalf("moved %d tasks, want 1", got)
	}
	assertMoved(t, p.taskPlacement(t, taskID), idle, full, rebalanceReasonBusy)
}

// soloMachineToolChange is a one-machine pool with a claude and a codex
// runtime, and a pooled agent switched from claude to codex with a run still
// queued on the claude runtime.
func soloMachineToolChange(t *testing.T, p *placementFixture) (claude, codex, taskID string) {
	t.Helper()
	claude = p.poolRuntime(t, "solo claude", "solo")
	codex = p.poolRuntime(t, "solo codex", "solo", testutil.Cols{"provider": "codex"})
	agentID := p.pooledAgent(t, "solo tool change agent")
	taskID = p.pooledTask(t, agentID, claude, "", placementJSON(PlacementTeam, time.Now(), ""))
	p.fx.Exec(t, `UPDATE agent SET pool_provider = 'codex' WHERE id = $1`, agentID)
	return claude, codex, taskID
}

func TestRebalanceIneligibleMovesWithinSameMachine(t *testing.T) {
	p := newPlacementFixture(t)
	claude, codex, taskID := soloMachineToolChange(t, p)
	if got := p.rebalance(t); got != 1 {
		t.Fatalf("moved %d tasks, want 1", got)
	}
	assertMoved(t, p.taskPlacement(t, taskID), codex, claude, rebalanceReasonIneligible)
}

func TestRelocateIneligibleMovesWithinSameMachine(t *testing.T) {
	p := newPlacementFixture(t)
	claude, codex, taskID := soloMachineToolChange(t, p)
	moved, err := p.svc.RelocateIneligiblePooledQueuedTasks(context.Background(), []pgtype.UUID{util.MustParseUUID(claude)}, PoolMoveReasonToolChanged)
	if err != nil {
		t.Fatalf("RelocateIneligiblePooledQueuedTasks: %v", err)
	}
	if moved != 1 {
		t.Fatalf("moved %d tasks, want 1", moved)
	}
	assertMoved(t, p.taskPlacement(t, taskID), codex, claude, PoolMoveReasonToolChanged)
}
