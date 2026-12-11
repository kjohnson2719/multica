package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// poolRoleMachine is one member's machine (two local runtimes on one daemon)
// plus a workspace admin who does not own it.
type poolRoleMachine struct {
	ownerID, adminID, daemonID string
	claudeID, codexID          string
}

func newPoolRoleMachine(t *testing.T, name string) poolRoleMachine {
	t.Helper()
	m := poolRoleMachine{daemonID: "pool-role-" + uuid.NewString()}
	m.ownerID = dbfx.User(t, name+" owner", "pool-role-owner-"+uuid.NewString()+"@example.com")
	dbfx.Member(t, testWorkspaceID, m.ownerID, "member")
	m.adminID = dbfx.User(t, name+" admin", "pool-role-admin-"+uuid.NewString()+"@example.com")
	dbfx.Member(t, testWorkspaceID, m.adminID, "admin")
	m.claudeID = m.runtime(t, name+" claude", "claude")
	m.codexID = m.runtime(t, name+" codex", "codex")
	return m
}

func (m poolRoleMachine) runtime(t *testing.T, name, provider string, over ...testutil.Cols) string {
	t.Helper()
	cols := testutil.Cols{
		"runtime_mode": "local",
		"provider":     provider,
		"daemon_id":    m.daemonID,
		"owner_id":     m.ownerID,
		"visibility":   "private",
	}
	for _, o := range over {
		for k, v := range o {
			cols[k] = v
		}
	}
	return dbfx.Runtime(t, name, cols)
}

func patchRuntime(t *testing.T, actorID, runtimeID string, body map[string]any) *testutil.Response {
	t.Helper()
	req := newRequestAs(actorID, http.MethodPatch, "/api/runtimes/"+runtimeID, body)
	return testutil.Call(t, testHandler.UpdateAgentRuntime, testutil.WithURLParams(req, "runtimeId", runtimeID))
}

func runtimePoolRole(t *testing.T, runtimeID string) string {
	t.Helper()
	var role string
	dbfx.QueryRow(t, `SELECT pool_role FROM agent_runtime WHERE id = $1`, runtimeID).Scan(&role)
	return role
}

func requireHandlerDB(t *testing.T) {
	t.Helper()
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
}

func TestUpdateRuntimePoolRoleOwnerOnly(t *testing.T) {
	requireHandlerDB(t)
	withFeatureFlag(t, testHandler, featureflags.AgentPoolsV1, true)
	m := newPoolRoleMachine(t, "Pool owner only")

	// A workspace admin (and the workspace owner) may rename the machine but
	// not lend it to the pool.
	for _, actor := range []string{m.adminID, testUserID} {
		patchRuntime(t, actor, m.claudeID, map[string]any{"pool_role": "team"}).Want(http.StatusForbidden)
		if got := runtimePoolRole(t, m.claudeID); got != "none" {
			t.Fatalf("pool_role = %q after a non-owner PATCH, want none", got)
		}
	}

	var resp AgentRuntimeResponse
	patchRuntime(t, m.ownerID, m.claudeID, map[string]any{"pool_role": "team"}).Want(http.StatusOK).JSON(&resp)
	if resp.PoolRole != "team" {
		t.Fatalf("response pool_role = %q, want team", resp.PoolRole)
	}

	// Echoing the current role alongside an admin's rename is not a change,
	// so it is not refused (same rule as visibility).
	patchRuntime(t, m.adminID, m.claudeID, map[string]any{"pool_role": "team", "custom_name": "Renamed"}).Want(http.StatusOK)
	patchRuntime(t, m.adminID, m.claudeID, map[string]any{"pool_role": "none"}).Want(http.StatusForbidden)
	if got := runtimePoolRole(t, m.claudeID); got != "team" {
		t.Fatalf("pool_role = %q, want team", got)
	}
}

func TestUpdateRuntimePoolRoleAppliesToMachine(t *testing.T) {
	requireHandlerDB(t)
	withFeatureFlag(t, testHandler, featureflags.AgentPoolsV1, true)
	m := newPoolRoleMachine(t, "Pool machine")
	// Same daemon_id, different owner: not this owner's to lend.
	otherOwner := dbfx.User(t, "Pool machine other owner", "pool-role-other-"+uuid.NewString()+"@example.com")
	dbfx.Member(t, testWorkspaceID, otherOwner, "member")
	foreign := m.runtime(t, "Pool machine foreign", "gemini", testutil.Cols{"owner_id": otherOwner})
	// Same owner, different machine.
	elsewhere := m.runtime(t, "Pool machine elsewhere", "claude", testutil.Cols{"daemon_id": "pool-role-" + uuid.NewString()})

	var resp AgentRuntimeResponse
	patchRuntime(t, m.ownerID, m.claudeID, map[string]any{"pool_role": "team"}).Want(http.StatusOK).JSON(&resp)
	if resp.PoolRole != "team" {
		t.Fatalf("response pool_role = %q, want team", resp.PoolRole)
	}
	for id, want := range map[string]string{m.claudeID: "team", m.codexID: "team", foreign: "none", elsewhere: "none"} {
		if got := runtimePoolRole(t, id); got != want {
			t.Fatalf("runtime %s pool_role = %q, want %q", id, got, want)
		}
	}

	patchRuntime(t, m.ownerID, m.codexID, map[string]any{"pool_role": "personal"}).Want(http.StatusOK)
	for _, id := range []string{m.claudeID, m.codexID} {
		if got := runtimePoolRole(t, id); got != "personal" {
			t.Fatalf("runtime %s pool_role = %q, want personal", id, got)
		}
	}

	// The list endpoint carries the field too.
	var list []AgentRuntimeResponse
	req := newRequestAs(m.ownerID, http.MethodGet, "/api/runtimes", nil)
	testutil.Call(t, testHandler.ListAgentRuntimes, req).Want(http.StatusOK).JSON(&list)
	idx := slices.IndexFunc(list, func(r AgentRuntimeResponse) bool { return r.ID == m.claudeID })
	if idx < 0 || list[idx].PoolRole != "personal" {
		t.Fatalf("listed runtime pool_role missing or wrong: idx=%d list=%+v", idx, list)
	}
}

func TestUpdateRuntimePoolRoleRejectsInvalidValue(t *testing.T) {
	requireHandlerDB(t)
	withFeatureFlag(t, testHandler, featureflags.AgentPoolsV1, true)
	m := newPoolRoleMachine(t, "Pool invalid")
	for _, bad := range []any{"everyone", "", "TEAM", 1} {
		patchRuntime(t, m.ownerID, m.claudeID, map[string]any{"pool_role": bad, "custom_name": "Should not apply"}).Want(http.StatusBadRequest)
	}
	var custom *string
	dbfx.QueryRow(t, `SELECT custom_name FROM agent_runtime WHERE id = $1`, m.claudeID).Scan(&custom)
	if got := runtimePoolRole(t, m.claudeID); got != "none" || custom != nil {
		t.Fatalf("rejected PATCH changed the runtime: pool_role=%q custom_name=%v", got, custom)
	}
}

func TestUpdateRuntimePoolRoleRejectsCloudRuntime(t *testing.T) {
	requireHandlerDB(t)
	withFeatureFlag(t, testHandler, featureflags.AgentPoolsV1, true)
	m := newPoolRoleMachine(t, "Pool cloud")
	cloud := m.runtime(t, "Pool cloud runtime", "pool_cloud_provider", testutil.Cols{"runtime_mode": "cloud", "daemon_id": nil})
	cloudWithDaemon := m.runtime(t, "Pool cloud daemon runtime", "pool_cloud_daemon_provider", testutil.Cols{"runtime_mode": "cloud"})
	noDaemon := m.runtime(t, "Pool local no daemon", "pool_local_nodaemon", testutil.Cols{"daemon_id": nil})
	for _, id := range []string{cloud, cloudWithDaemon, noDaemon} {
		patchRuntime(t, m.ownerID, id, map[string]any{"pool_role": "team"}).Want(http.StatusBadRequest)
		if got := runtimePoolRole(t, id); got != "none" {
			t.Fatalf("runtime %s pool_role = %q, want none", id, got)
		}
	}
	// The local runtimes on the machine were not touched by the cloud row.
	if got := runtimePoolRole(t, m.claudeID); got != "none" {
		t.Fatalf("machine runtime pool_role = %q, want none", got)
	}
}

func TestUpdateRuntimePoolRoleFlagOff404(t *testing.T) {
	requireHandlerDB(t)
	withFeatureFlag(t, testHandler, featureflags.AgentPoolsV1, false)
	m := newPoolRoleMachine(t, "Pool flag off")
	patchRuntime(t, m.ownerID, m.claudeID, map[string]any{"pool_role": "team"}).Want(http.StatusNotFound)
	if got := runtimePoolRole(t, m.claudeID); got != "none" {
		t.Fatalf("pool_role = %q with the flag off, want none", got)
	}
	// Requests without pool_role are unaffected by the flag.
	patchRuntime(t, m.ownerID, m.claudeID, map[string]any{"custom_name": "Flag off rename"}).Want(http.StatusOK)
}

// Clients that send the whole runtime object back echo pool_role; with the
// flag off an unchanged value must not turn every rename into a 404.
func TestUpdateRuntimePoolRoleFlagOffEchoIsNoop(t *testing.T) {
	requireHandlerDB(t)
	withFeatureFlag(t, testHandler, featureflags.AgentPoolsV1, false)
	m := newPoolRoleMachine(t, "Pool flag off echo")
	for _, actor := range []string{m.ownerID, m.adminID} {
		name := "Echo rename by " + actor
		var resp AgentRuntimeResponse
		patchRuntime(t, actor, m.claudeID, map[string]any{"custom_name": name, "pool_role": "none"}).Want(http.StatusOK).JSON(&resp)
		if resp.CustomName == nil || *resp.CustomName != name || resp.PoolRole != "none" {
			t.Fatalf("response = custom_name %v pool_role %q, want %q / none", resp.CustomName, resp.PoolRole, name)
		}
	}
	// A real change is still hidden behind the flag, and applies nothing.
	patchRuntime(t, m.ownerID, m.claudeID, map[string]any{"custom_name": "Should not apply", "pool_role": "team"}).Want(http.StatusNotFound)
	var custom *string
	dbfx.QueryRow(t, `SELECT custom_name FROM agent_runtime WHERE id = $1`, m.claudeID).Scan(&custom)
	if got := runtimePoolRole(t, m.claudeID); got != "none" || custom == nil || *custom == "Should not apply" {
		t.Fatalf("refused PATCH changed the runtime: pool_role=%q custom_name=%v", got, custom)
	}
}

// queuePooledTask creates a pooled claude agent owned by testUserID with one
// queued team task on runtimeID.
func queuePooledTask(t *testing.T, name, runtimeID string) (agentID, taskID string) {
	t.Helper()
	agentID = dbfx.Agent(t, name+" pooled agent", "", testutil.Cols{
		"placement_mode": "pooled",
		"pool_provider":  "claude",
	})
	taskID = dbfx.Task(t, agentID, testutil.Cols{
		"runtime_id": runtimeID,
		"issue_id":   dbfx.Issue(t, name+" pooled work"),
		"placement":  testutil.Raw(`'{"rule":"team"}'::jsonb`),
	})
	return agentID, taskID
}

// queuePooledTaskFor queues another task for agentID on runtimeID whose
// placement names poolOriginator.
func queuePooledTaskFor(t *testing.T, agentID, runtimeID, poolOriginator string) string {
	t.Helper()
	return dbfx.Task(t, agentID, testutil.Cols{
		"runtime_id": runtimeID,
		"issue_id":   dbfx.Issue(t, "pooled work for "+poolOriginator),
		"placement":  testutil.Raw(fmt.Sprintf(`'{"rule":"team","pool_originator":"%s"}'::jsonb`, poolOriginator)),
	})
}

type queuedTaskState struct {
	runtimeID, status string
	placement         map[string]any
}

func pooledTaskState(t *testing.T, taskID string) queuedTaskState {
	t.Helper()
	var s queuedTaskState
	var runtimeID *string
	var raw []byte
	dbfx.QueryRow(t, `SELECT runtime_id::text, status, placement FROM agent_task_queue WHERE id = $1`, taskID).Scan(&runtimeID, &s.status, &raw)
	if runtimeID != nil {
		s.runtimeID = *runtimeID
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &s.placement); err != nil {
			t.Fatalf("decode placement %s: %v", raw, err)
		}
	}
	return s
}

func assertPooledTaskMoved(t *testing.T, taskID, from, to, reason string) {
	t.Helper()
	s := pooledTaskState(t, taskID)
	if s.status != "queued" || s.runtimeID != to {
		t.Fatalf("task = %+v, want queued on %s", s, to)
	}
	if s.placement["moved_from"] != from || s.placement["move_reason"] != reason {
		t.Fatalf("placement = %v, want moved_from=%s move_reason=%s", s.placement, from, reason)
	}
}

func TestPoolRoleNarrowingRelocatesQueued(t *testing.T) {
	requireHandlerDB(t)
	withFeatureFlag(t, testHandler, featureflags.AgentPoolsV1, true)
	for _, tc := range []struct {
		from, to string
		// ownerRunStays: the machine still accepts runs its owner originated.
		ownerRunStays bool
	}{{"team", "none", false}, {"team", "personal", true}, {"personal", "none", false}} {
		t.Run(tc.from+"_to_"+tc.to, func(t *testing.T) {
			m := newPoolRoleMachine(t, "Pool narrowing "+tc.from+" "+tc.to)
			dbfx.Exec(t, `UPDATE agent_runtime SET pool_role = $2 WHERE daemon_id = $1`, m.daemonID, tc.from)
			other := newPoolRoleMachine(t, "Pool narrowing dest "+tc.from+" "+tc.to)
			dbfx.Exec(t, `UPDATE agent_runtime SET pool_role = 'team' WHERE daemon_id = $1`, other.daemonID)
			agentID, noOriginator := queuePooledTask(t, "Pool narrowing "+tc.from+" "+tc.to, m.claudeID)
			ownerRun := queuePooledTaskFor(t, agentID, m.claudeID, m.ownerID)
			teammateRun := queuePooledTaskFor(t, agentID, m.claudeID, m.adminID)

			patchRuntime(t, m.ownerID, m.codexID, map[string]any{"pool_role": tc.to}).Want(http.StatusOK)

			if tc.from == "team" {
				// A personal machine never takes these, so they were only ever
				// valid on a team machine.
				assertPooledTaskMoved(t, noOriginator, m.claudeID, other.claudeID, "runtime_left_pool")
				assertPooledTaskMoved(t, teammateRun, m.claudeID, other.claudeID, "runtime_left_pool")
			}
			if tc.ownerRunStays {
				if s := pooledTaskState(t, ownerRun); s.status != "queued" || s.runtimeID != m.claudeID || s.placement["moved_from"] != nil {
					t.Fatalf("owner's own run = %+v, want still queued on %s (a personal machine accepts it)", s, m.claudeID)
				}
			} else {
				assertPooledTaskMoved(t, ownerRun, m.claudeID, other.claudeID, "runtime_left_pool")
			}
		})
	}

	// Widening never relocates.
	t.Run("none_to_team", func(t *testing.T) {
		m := newPoolRoleMachine(t, "Pool widening")
		other := newPoolRoleMachine(t, "Pool widening dest")
		dbfx.Exec(t, `UPDATE agent_runtime SET pool_role = 'team' WHERE daemon_id = $1`, other.daemonID)
		dbfx.Exec(t, `UPDATE agent_runtime SET pool_role = 'personal' WHERE daemon_id = $1`, m.daemonID)
		_, taskID := queuePooledTask(t, "Pool widening", m.claudeID)
		patchRuntime(t, m.ownerID, m.claudeID, map[string]any{"pool_role": "team"}).Want(http.StatusOK)
		if s := pooledTaskState(t, taskID); s.runtimeID != m.claudeID || s.placement["moved_from"] != nil {
			t.Fatalf("widening moved the task: %+v", s)
		}
	})
}

// Making a pool member private neither lists, cancels nor unbinds pooled work:
// pool role, not visibility, decides where pooled agents run.
func TestVisibilityPrivateDoesNotCancelPooledTasks(t *testing.T) {
	requireHandlerDB(t)
	m := newPoolRoleMachine(t, "Pool visibility")
	dbfx.Exec(t, `UPDATE agent_runtime SET pool_role = 'team', visibility = 'public' WHERE id = $1`, m.claudeID)

	teammate := dbfx.User(t, "Pool visibility teammate", "pool-vis-"+uuid.NewString()+"@example.com")
	dbfx.Member(t, testWorkspaceID, teammate, "member")
	// A teammate's bound agent: still revoked as before.
	boundAgent := dbfx.Agent(t, "Pool visibility bound agent", m.claudeID, testutil.Cols{"owner_id": teammate, "runtime_mode": "local"})
	// The teammate's pooled agent with a queued run on this machine.
	pooledAgent := dbfx.Agent(t, "Pool visibility pooled agent", "", testutil.Cols{
		"owner_id": teammate, "placement_mode": "pooled", "pool_provider": "claude",
	})
	pooledTask := dbfx.Task(t, pooledAgent, testutil.Cols{
		"runtime_id": m.claudeID,
		"issue_id":   dbfx.Issue(t, "pool visibility work"),
		"placement":  testutil.Raw(`'{"rule":"team"}'::jsonb`),
	})

	var plan struct {
		Agents  []struct{ ID string } `json:"nonowner_agents"`
		TaskIDs []string              `json:"active_task_ids"`
	}
	patchRuntime(t, m.ownerID, m.claudeID, map[string]any{"visibility": "private"}).Want(http.StatusConflict).JSON(&plan)
	if len(plan.Agents) != 1 || plan.Agents[0].ID != boundAgent {
		t.Fatalf("plan agents = %+v, want only the bound agent %s", plan.Agents, boundAgent)
	}
	if len(plan.TaskIDs) != 0 {
		t.Fatalf("plan tasks = %v, want none (the pooled run is not revoked)", plan.TaskIDs)
	}

	runtimePrivacyRequest(t, m.claudeID, m.ownerID, map[string]any{
		"expected_nonowner_agent_ids": []string{boundAgent},
		"expected_task_ids":           []string{},
	}).Want(http.StatusOK)

	if s := pooledTaskState(t, pooledTask); s.status != "queued" || s.runtimeID != m.claudeID {
		t.Fatalf("pooled task = %+v, want still queued on %s", s, m.claudeID)
	}
	var boundRuntime *string
	dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent WHERE id = $1`, boundAgent).Scan(&boundRuntime)
	if boundRuntime != nil {
		t.Fatalf("bound agent still on runtime %s, want unbound", *boundRuntime)
	}
}

func TestRuntimeGCSkipsPoolMembers(t *testing.T) {
	requireHandlerDB(t)
	ctx := context.Background()
	m := newPoolRoleMachine(t, "Pool GC")
	stale := testutil.Cols{"status": "offline", "last_seen_at": testutil.Raw("now() - interval '3 hours'")}
	member := m.runtime(t, "Pool GC team", "pool_gc_team", stale, testutil.Cols{"pool_role": "team"})
	personal := m.runtime(t, "Pool GC personal", "pool_gc_personal", stale, testutil.Cols{"pool_role": "personal"})
	control := m.runtime(t, "Pool GC none", "pool_gc_none", stale)

	const staleSeconds = 3600
	rows, err := testHandler.Queries.ListStaleOfflineRuntimeGCCandidates(ctx, db.ListStaleOfflineRuntimeGCCandidatesParams{
		StaleSeconds: staleSeconds,
		MaxPerTick:   1_000_000,
	})
	if err != nil {
		t.Fatalf("list GC candidates: %v", err)
	}
	listed := map[string]bool{}
	for _, id := range rows {
		listed[uuidToString(id)] = true
	}
	for id, want := range map[string]bool{member: false, personal: false, control: true} {
		if listed[id] != want {
			t.Fatalf("GC candidate %s listed = %v, want %v", id, listed[id], want)
		}
		eligible, err := testHandler.Queries.IsAgentRuntimeEligibleForGC(ctx, db.IsAgentRuntimeEligibleForGCParams{
			ID: parseUUID(id), StaleSeconds: staleSeconds,
		})
		if err != nil {
			t.Fatalf("IsAgentRuntimeEligibleForGC: %v", err)
		}
		if eligible != want {
			t.Fatalf("runtime %s GC eligible = %v, want %v", id, eligible, want)
		}
	}
}

// Deleting a pool member re-places its queued pooled runs before the teardown
// would cancel them.
func TestTeardownRelocatesQueuedPooledTasksOnRuntimeDelete(t *testing.T) {
	requireHandlerDB(t)
	m := newPoolRoleMachine(t, "Pool delete")
	dbfx.Exec(t, `UPDATE agent_runtime SET pool_role = 'team' WHERE daemon_id = $1`, m.daemonID)
	other := newPoolRoleMachine(t, "Pool delete dest")
	dbfx.Exec(t, `UPDATE agent_runtime SET pool_role = 'team' WHERE daemon_id = $1`, other.daemonID)
	_, taskID := queuePooledTask(t, "Pool delete", m.claudeID)

	req := newRequestAs(m.ownerID, http.MethodDelete, "/api/runtimes/"+m.claudeID, nil)
	testutil.Call(t, testHandler.DeleteAgentRuntime, testutil.WithURLParams(req, "runtimeId", m.claudeID)).Want(http.StatusOK)

	assertPooledTaskMoved(t, taskID, m.claudeID, other.claudeID, "runtime_deleted")
	var n int
	dbfx.QueryRow(t, `SELECT count(*) FROM agent_runtime WHERE id = $1`, m.claudeID).Scan(&n)
	if n != 0 {
		t.Fatalf("runtime %s still exists after delete", m.claudeID)
	}
}
