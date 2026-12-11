package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// pooledTestProvider returns a provider name no other test uses, so the
// workspace-wide pool eligibility of this test's runtimes cannot be disturbed
// by (or disturb) runtimes other tests create in the shared workspace.
func pooledTestProvider() string {
	return "pool-test-" + uuid.NewString()[:8]
}

// poolMachine inserts one local runtime on its own machine.
func poolMachine(t *testing.T, name, provider, role, ownerID, status string) string {
	t.Helper()
	return poolMachineOn(t, "pool-agent-"+uuid.NewString(), name, provider, role, ownerID, status)
}

// poolMachineOn inserts one local runtime on the given machine (daemon).
func poolMachineOn(t *testing.T, daemonID, name, provider, role, ownerID, status string) string {
	t.Helper()
	return dbfx.Runtime(t, name, testutil.Cols{
		"runtime_mode": "local",
		"provider":     provider,
		"daemon_id":    daemonID,
		"pool_role":    role,
		"owner_id":     ownerID,
		"status":       status,
	})
}

func createAgentAs(t *testing.T, body map[string]any) *testutil.Response {
	t.Helper()
	return testutil.Call(t, testHandler.CreateAgent, newRequest(http.MethodPost, "/api/agents", body))
}

func patchAgent(t *testing.T, agentID string, body map[string]any) *testutil.Response {
	t.Helper()
	req := withURLParam(newRequest(http.MethodPatch, "/api/agents/"+agentID, body), "id", agentID)
	return testutil.Call(t, testHandler.UpdateAgent, req)
}

type agentPlacementRow struct {
	mode, runtimeID, provider, profileID string
}

func readAgentPlacement(t *testing.T, agentID string) agentPlacementRow {
	t.Helper()
	var row agentPlacementRow
	dbfx.QueryRow(t, `SELECT placement_mode, COALESCE(runtime_id::text, ''), COALESCE(pool_provider, ''),
		COALESCE(pool_runtime_profile_id::text, '') FROM agent WHERE id = $1`, agentID).
		Scan(&row.mode, &row.runtimeID, &row.provider, &row.profileID)
	return row
}

func deleteAgentOnCleanup(t *testing.T, agentID string) {
	t.Helper()
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM agent WHERE id = $1`, agentID)
	})
}

func TestCreatePooledAgentWithoutRuntime(t *testing.T) {
	requireHandlerDB(t)
	withFeatureFlag(t, testHandler, featureflags.AgentPoolsV1, true)

	var resp AgentResponse
	createAgentAs(t, map[string]any{
		"name":           "Pooled create " + uuid.NewString(),
		"placement_mode": "pooled",
		"pool_provider":  "claude",
	}).Want(http.StatusCreated).JSON(&resp)
	deleteAgentOnCleanup(t, resp.ID)

	if resp.PlacementMode != "pooled" || resp.PoolProvider == nil || *resp.PoolProvider != "claude" || resp.PoolRuntimeProfileID != nil {
		t.Fatalf("response placement = %q/%v/%v, want pooled/claude/nil", resp.PlacementMode, resp.PoolProvider, resp.PoolRuntimeProfileID)
	}
	if resp.RuntimeID != "" || !resp.RuntimeBound {
		t.Fatalf("response runtime_id=%q runtime_bound=%v, want empty and true", resp.RuntimeID, resp.RuntimeBound)
	}
	if got := readAgentPlacement(t, resp.ID); got != (agentPlacementRow{mode: "pooled", provider: "claude"}) {
		t.Fatalf("stored placement = %+v, want pooled/claude with no runtime", got)
	}

	// A custom runtime profile of this workspace is a tool too.
	profileID := dbfx.Insert(t, "runtime_profile", testutil.Cols{
		"workspace_id":    testWorkspaceID,
		"display_name":    "Pooled create profile " + uuid.NewString(),
		"protocol_family": "codex",
		"command_name":    "codex",
		"created_by":      testUserID,
	})
	var profiled AgentResponse
	createAgentAs(t, map[string]any{
		"name":                    "Pooled create profile " + uuid.NewString(),
		"placement_mode":          "pooled",
		"pool_runtime_profile_id": profileID,
	}).Want(http.StatusCreated).JSON(&profiled)
	deleteAgentOnCleanup(t, profiled.ID)
	if got := readAgentPlacement(t, profiled.ID); got != (agentPlacementRow{mode: "pooled", profileID: profileID}) {
		t.Fatalf("stored placement = %+v, want pooled on profile %s", got, profileID)
	}

	// A profile that is not in this workspace is refused.
	createAgentAs(t, map[string]any{
		"name":                    "Pooled create missing profile " + uuid.NewString(),
		"placement_mode":          "pooled",
		"pool_runtime_profile_id": uuid.NewString(),
	}).Want(http.StatusBadRequest)
	// So is an unknown placement mode.
	createAgentAs(t, map[string]any{
		"name":           "Pooled create bad mode " + uuid.NewString(),
		"placement_mode": "floating",
		"pool_provider":  "claude",
	}).Want(http.StatusBadRequest)
	// A bound agent still needs its runtime.
	createAgentAs(t, map[string]any{
		"name": "Bound create no runtime " + uuid.NewString(),
	}).Want(http.StatusBadRequest)
}

func TestCreatePooledAgentFlagOff400(t *testing.T) {
	requireHandlerDB(t)
	withFeatureFlag(t, testHandler, featureflags.AgentPoolsV1, false)

	name := "Pooled flag off " + uuid.NewString()
	createAgentAs(t, map[string]any{
		"name":           name,
		"placement_mode": "pooled",
		"pool_provider":  "claude",
	}).Want(http.StatusBadRequest)
	var count int
	dbfx.QueryRow(t, `SELECT count(*) FROM agent WHERE name = $1`, name).Scan(&count)
	if count != 0 {
		t.Fatalf("agent rows = %d after a refused create, want 0", count)
	}
}

func TestCreatePooledAgentRequiresOneTool(t *testing.T) {
	requireHandlerDB(t)
	withFeatureFlag(t, testHandler, featureflags.AgentPoolsV1, true)

	profileID := dbfx.Insert(t, "runtime_profile", testutil.Cols{
		"workspace_id":    testWorkspaceID,
		"display_name":    "Pooled one tool profile " + uuid.NewString(),
		"protocol_family": "claude",
		"command_name":    "claude",
		"created_by":      testUserID,
	})
	for name, body := range map[string]map[string]any{
		"neither":        {"placement_mode": "pooled"},
		"blank provider": {"placement_mode": "pooled", "pool_provider": "  "},
		"both":           {"placement_mode": "pooled", "pool_provider": "claude", "pool_runtime_profile_id": profileID},
		"with runtime":   {"placement_mode": "pooled", "pool_provider": "claude", "runtime_id": poolMachine(t, "Pooled one tool rt", "claude", "none", testUserID, "online")},
	} {
		t.Run(name, func(t *testing.T) {
			body["name"] = "Pooled one tool " + uuid.NewString()
			createAgentAs(t, body).Want(http.StatusBadRequest)
		})
	}
}

// pool_provider must name a built-in CLI a daemon can register locally: a
// cloud-only provider or an unknown string would leave the agent with no
// machine that could ever run it.
func TestPooledProviderMustBeLocalBuiltin(t *testing.T) {
	requireHandlerDB(t)
	withFeatureFlag(t, testHandler, featureflags.AgentPoolsV1, true)

	for _, provider := range []string{"qoder_cloud", "no-such-cli", "Claude"} {
		createAgentAs(t, map[string]any{
			"name":           "Pooled bad provider " + uuid.NewString(),
			"placement_mode": "pooled",
			"pool_provider":  provider,
		}).Want(http.StatusBadRequest)
	}
	for _, provider := range []string{"codex", "omp", "qoderclicn"} {
		var resp AgentResponse
		createAgentAs(t, map[string]any{
			"name":           "Pooled good provider " + uuid.NewString(),
			"placement_mode": "pooled",
			"pool_provider":  provider,
		}).Want(http.StatusCreated).JSON(&resp)
		deleteAgentOnCleanup(t, resp.ID)
		if provider == "codex" {
			patchAgent(t, resp.ID, map[string]any{"pool_provider": "qoder_cloud"}).Want(http.StatusBadRequest)
			if got := readAgentPlacement(t, resp.ID); got.provider != "codex" {
				t.Fatalf("provider after refused patch = %q, want codex", got.provider)
			}
		}
	}
}

func TestUpdateBoundToPooledClearsRuntimeKeepsQueued(t *testing.T) {
	requireHandlerDB(t)
	runtimeID := poolMachine(t, "Bound to pooled runtime", "claude", "none", testUserID, "online")
	agentID := dbfx.Agent(t, "Bound to pooled "+uuid.NewString(), runtimeID, testutil.Cols{"runtime_mode": "local"})
	queuedID := dbfx.Task(t, agentID, testutil.Cols{"runtime_id": runtimeID, "issue_id": dbfx.Issue(t, "bound to pooled queued")})

	// The flag gates switching to pooled.
	withFeatureFlag(t, testHandler, featureflags.AgentPoolsV1, false)
	patchAgent(t, agentID, map[string]any{"placement_mode": "pooled", "pool_provider": "claude"}).Want(http.StatusBadRequest)
	if got := readAgentPlacement(t, agentID); got.mode != "bound" || got.runtimeID != runtimeID {
		t.Fatalf("placement after refused switch = %+v, want bound on %s", got, runtimeID)
	}

	withFeatureFlag(t, testHandler, featureflags.AgentPoolsV1, true)
	// A pooled agent needs exactly one tool.
	patchAgent(t, agentID, map[string]any{"placement_mode": "pooled"}).Want(http.StatusBadRequest)

	var resp AgentResponse
	patchAgent(t, agentID, map[string]any{"placement_mode": "pooled", "pool_provider": "claude"}).Want(http.StatusOK).JSON(&resp)
	if resp.PlacementMode != "pooled" || resp.RuntimeID != "" {
		t.Fatalf("response placement_mode=%q runtime_id=%q, want pooled and empty", resp.PlacementMode, resp.RuntimeID)
	}
	// runtime_id must be NULL: inserts COALESCE the agent's runtime first, and
	// the claim fence admits a matching binding without eligibility.
	if got := readAgentPlacement(t, agentID); got != (agentPlacementRow{mode: "pooled", provider: "claude"}) {
		t.Fatalf("stored placement = %+v, want pooled/claude with runtime_id NULL", got)
	}
	if got := taskRuntimes(t, queuedID)[queuedID]; got != runtimeID {
		t.Fatalf("queued task runtime = %s, want it left on %s", got, runtimeID)
	}

	// Editing an already-pooled agent's tool is not gated by the flag.
	withFeatureFlag(t, testHandler, featureflags.AgentPoolsV1, false)
	patchAgent(t, agentID, map[string]any{"pool_provider": "codex"}).Want(http.StatusOK)
	if got := readAgentPlacement(t, agentID); got != (agentPlacementRow{mode: "pooled", provider: "codex"}) {
		t.Fatalf("stored placement = %+v, want pooled/codex", got)
	}
}

// Runs queued while the agent was bound get a placement at the switch, so a
// human's own run stays eligible for that human's personal machine instead of
// reading as team-only (NULL placement) and stranding when only personal
// machines can run the agent.
func TestUpdateBoundToPooledStampsQueuedPlacement(t *testing.T) {
	requireHandlerDB(t)
	withFeatureFlag(t, testHandler, featureflags.AgentPoolsV1, true)
	laptop := poolMachine(t, "Bound to pooled laptop", "claude", "personal", testUserID, "online")
	agentID := dbfx.Agent(t, "Bound to pooled stamp "+uuid.NewString(), laptop, testutil.Cols{"runtime_mode": "local"})
	task := func(status, source, evidence string) string {
		cols := testutil.Cols{
			"runtime_id": laptop, "issue_id": dbfx.Issue(t, "bound era "+source+" "+evidence), "status": status,
			"originator_user_id": testUserID, "accountable_user_id": testUserID, "originator_source": source,
		}
		if evidence != "" {
			cols["trigger_evidence_kind"] = evidence
		}
		if status == "deferred" {
			cols["fire_at"] = testutil.Raw("now() + interval '1 hour'")
		}
		return dbfx.Task(t, agentID, cols)
	}
	comment := task("queued", "direct_human", "comment")
	chat := task("deferred", "direct_human", "chat")
	creatorFallback := task("queued", "direct_human", "issue_assignment")
	delegated := task("queued", "delegation", "comment")
	running := task("running", "direct_human", "comment")

	patchAgent(t, agentID, map[string]any{"placement_mode": "pooled", "pool_provider": "claude"}).Want(http.StatusOK)

	read := func(taskID string) (status, rule, placedAt, poolOriginator string, hasPlacement bool) {
		t.Helper()
		dbfx.QueryRow(t, `SELECT status, placement IS NOT NULL, COALESCE(placement->>'rule', ''),
			COALESCE(placement->>'placed_at', ''), COALESCE(placement->>'pool_originator', '')
			FROM agent_task_queue WHERE id = $1`, taskID).Scan(&status, &hasPlacement, &rule, &placedAt, &poolOriginator)
		return
	}
	for _, tc := range []struct {
		name, taskID, wantStatus, wantOriginator string
	}{
		{"member comment", comment, "queued", testUserID},
		{"chat (deferred)", chat, "deferred", testUserID},
		{"issue-creator fallback", creatorFallback, "queued", ""},
		{"delegation", delegated, "queued", ""},
	} {
		status, rule, placedAt, originator, has := read(tc.taskID)
		if !has || rule != "team" || placedAt == "" {
			t.Errorf("%s: placement has=%v rule=%q placed_at=%q, want a team placement stamped now", tc.name, has, rule, placedAt)
		}
		if status != tc.wantStatus {
			t.Errorf("%s: status = %q, want %q", tc.name, status, tc.wantStatus)
		}
		if originator != tc.wantOriginator {
			t.Errorf("%s: pool_originator = %q, want %q", tc.name, originator, tc.wantOriginator)
		}
	}
	if _, _, _, _, has := read(running); has {
		t.Error("a running task gained a placement")
	}
	// The human's own run may still use their laptop.
	eligible, err := testHandler.Queries.IsPoolRuntimeEligible(context.Background(), db.IsPoolRuntimeEligibleParams{
		AgentID: parseUUID(agentID), RuntimeID: parseUUID(laptop), OriginatorUserID: parseUUID(testUserID),
	})
	if err != nil || !eligible {
		t.Fatalf("laptop eligible for the member's own run = %v, %v; want true", eligible, err)
	}
}

func TestUpdatePooledToolRelocatesIneligibleQueued(t *testing.T) {
	requireHandlerDB(t)
	oldTool, newTool := pooledTestProvider(), "zcode" // the new tool goes through the API: a real CLI
	oldRuntime := poolMachine(t, "Pooled tool old", oldTool, "team", testUserID, "online")
	newRuntime := poolMachine(t, "Pooled tool new", newTool, "team", testUserID, "online")
	agentID := dbfx.Agent(t, "Pooled tool change "+uuid.NewString(), "", testutil.Cols{
		"runtime_mode": "local", "placement_mode": "pooled", "pool_provider": oldTool,
	})
	queuedID := dbfx.Task(t, agentID, testutil.Cols{
		"runtime_id": oldRuntime, "issue_id": dbfx.Issue(t, "pooled tool change"),
		"placement": testutil.Raw(`'{"rule":"team"}'::jsonb`),
	})

	patchAgent(t, agentID, map[string]any{"pool_provider": newTool}).Want(http.StatusOK)
	if got := taskRuntimes(t, queuedID)[queuedID]; got != newRuntime {
		t.Fatalf("queued task runtime = %s, want moved to %s", got, newRuntime)
	}
	if reason := taskMoveReason(t, queuedID); reason != service.PoolMoveReasonToolChanged {
		t.Fatalf("move_reason = %q, want %q", reason, service.PoolMoveReasonToolChanged)
	}
}

func taskMoveReason(t *testing.T, taskID string) string {
	t.Helper()
	var reason string
	dbfx.QueryRow(t, `SELECT COALESCE(placement->>'move_reason', '') FROM agent_task_queue WHERE id = $1`, taskID).Scan(&reason)
	return reason
}

// A one-machine pool: the run moves to the same machine's runtime for the new
// tool instead of being stranded on the old one.
func TestUpdatePooledToolRelocatesWithinSameMachine(t *testing.T) {
	requireHandlerDB(t)
	oldTool, newTool := pooledTestProvider(), "zeroclaw" // the new tool goes through the API: a real CLI
	daemonID := "pool-agent-solo-" + uuid.NewString()
	oldRuntime := poolMachineOn(t, daemonID, "Pooled solo old", oldTool, "team", testUserID, "online")
	newRuntime := poolMachineOn(t, daemonID, "Pooled solo new", newTool, "team", testUserID, "online")
	agentID := dbfx.Agent(t, "Pooled solo tool change "+uuid.NewString(), "", testutil.Cols{
		"runtime_mode": "local", "placement_mode": "pooled", "pool_provider": oldTool,
	})
	queuedID := dbfx.Task(t, agentID, testutil.Cols{
		"runtime_id": oldRuntime, "issue_id": dbfx.Issue(t, "pooled solo tool change"),
		"placement": testutil.Raw(`'{"rule":"team"}'::jsonb`),
	})

	patchAgent(t, agentID, map[string]any{"pool_provider": newTool}).Want(http.StatusOK)
	if got := taskRuntimes(t, queuedID)[queuedID]; got != newRuntime {
		t.Fatalf("queued task runtime = %s, want moved to %s on the same machine", got, newRuntime)
	}
	if reason := taskMoveReason(t, queuedID); reason != service.PoolMoveReasonToolChanged {
		t.Fatalf("move_reason = %q, want %q", reason, service.PoolMoveReasonToolChanged)
	}
}

func TestUpdatePooledToBoundRequiresRuntime(t *testing.T) {
	requireHandlerDB(t)
	tool := pooledTestProvider()
	poolRuntime := poolMachine(t, "Pooled to bound pool", tool, "team", testUserID, "online")
	agentID := dbfx.Agent(t, "Pooled to bound "+uuid.NewString(), "", testutil.Cols{
		"runtime_mode": "local", "placement_mode": "pooled", "pool_provider": tool,
	})
	queuedID := dbfx.Task(t, agentID, testutil.Cols{
		"runtime_id": poolRuntime, "issue_id": dbfx.Issue(t, "pooled to bound"),
		"placement": testutil.Raw(`'{"rule":"team","pool_originator":"` + testUserID + `"}'::jsonb`),
	})

	patchAgent(t, agentID, map[string]any{"placement_mode": "bound"}).Want(http.StatusBadRequest)
	if got := readAgentPlacement(t, agentID); got.mode != "pooled" {
		t.Fatalf("placement after refused switch = %+v, want pooled", got)
	}

	target := poolMachine(t, "Pooled to bound target", "claude", "none", testUserID, "online")
	var resp AgentResponse
	patchAgent(t, agentID, map[string]any{"placement_mode": "bound", "runtime_id": target}).Want(http.StatusOK).JSON(&resp)
	if resp.PlacementMode != "bound" || resp.RuntimeID != target || resp.PoolProvider != nil {
		t.Fatalf("response = %q/%q/%v, want bound on %s with no pool tool", resp.PlacementMode, resp.RuntimeID, resp.PoolProvider, target)
	}
	if got := readAgentPlacement(t, agentID); got != (agentPlacementRow{mode: "bound", runtimeID: target}) {
		t.Fatalf("stored placement = %+v, want bound on %s", got, target)
	}
	if got := taskRuntimes(t, queuedID)[queuedID]; got != target {
		t.Fatalf("queued task runtime = %s, want reassigned to %s", got, target)
	}
	// A bound agent's runs have no pool placement.
	if placement := taskPlacementRaw(t, queuedID); placement != "" {
		t.Fatalf("reassigned task placement = %s, want NULL", placement)
	}

	// A bound -> bound rebind leaves placement alone.
	marked := dbfx.Task(t, agentID, testutil.Cols{
		"runtime_id": target, "issue_id": dbfx.Issue(t, "bound rebind keeps placement"),
		"placement": testutil.Raw(`'{"rule":"team"}'::jsonb`),
	})
	next := poolMachine(t, "Pooled to bound next", "claude", "none", testUserID, "online")
	patchAgent(t, agentID, map[string]any{"runtime_id": next}).Want(http.StatusOK)
	if got := taskRuntimes(t, marked)[marked]; got != next {
		t.Fatalf("rebound task runtime = %s, want %s", got, next)
	}
	if placement := taskPlacementRaw(t, marked); placement == "" {
		t.Fatal("bound -> bound rebind cleared a task's placement")
	}
}

func taskPlacementRaw(t *testing.T, taskID string) string {
	t.Helper()
	var raw string
	dbfx.QueryRow(t, `SELECT COALESCE(placement::text, '') FROM agent_task_queue WHERE id = $1`, taskID).Scan(&raw)
	return raw
}

func TestPooledAgentResponseFields(t *testing.T) {
	requireHandlerDB(t)
	tool := pooledTestProvider()
	other := dbfx.User(t, "Pooled fields other", "pool-fields-"+uuid.NewString()+"@example.com")
	dbfx.Member(t, testWorkspaceID, other, "member")
	poolMachine(t, "Pooled fields team", tool, "team", other, "online")
	poolMachine(t, "Pooled fields mine", tool, "personal", testUserID, "online")
	poolMachine(t, "Pooled fields theirs", tool, "personal", other, "online")
	poolMachine(t, "Pooled fields team offline", tool, "team", other, "offline")
	poolMachine(t, "Pooled fields not pooled", tool, "none", testUserID, "online")
	poolMachine(t, "Pooled fields other tool", pooledTestProvider(), "team", testUserID, "online")

	agentID := dbfx.Agent(t, "Pooled fields "+uuid.NewString(), "", testutil.Cols{
		"runtime_mode": "local", "placement_mode": "pooled", "pool_provider": tool,
	})
	idleID := dbfx.Agent(t, "Pooled fields idle "+uuid.NewString(), "", testutil.Cols{
		"runtime_mode": "local", "placement_mode": "pooled", "pool_provider": pooledTestProvider(),
	})

	var raw map[string]json.RawMessage
	req := withURLParam(newRequest(http.MethodGet, "/api/agents/"+agentID, nil), "id", agentID)
	testutil.Call(t, testHandler.GetAgent, req).Want(http.StatusOK).JSON(&raw)
	for _, key := range []string{"placement_mode", "pool_provider", "pool_runtime_profile_id", "pool_machines_online"} {
		if _, ok := raw[key]; !ok {
			t.Fatalf("agent response has no %q: %s", key, raw)
		}
	}
	var resp AgentResponse
	testutil.Call(t, testHandler.GetAgent, withURLParam(newRequest(http.MethodGet, "/api/agents/"+agentID, nil), "id", agentID)).
		Want(http.StatusOK).JSON(&resp)
	// Team machine plus the viewer's own personal machine; someone else's
	// personal machine, offline, out-of-pool and other-tool runtimes do not count.
	if resp.PlacementMode != "pooled" || resp.PoolProvider == nil || *resp.PoolProvider != tool ||
		resp.PoolRuntimeProfileID != nil || !resp.RuntimeBound || resp.PoolMachinesOnline != 2 || resp.RuntimeAvailability != "online" {
		t.Fatalf("pooled agent response = mode %q provider %v profile %v bound %v machines %d availability %q",
			resp.PlacementMode, resp.PoolProvider, resp.PoolRuntimeProfileID, resp.RuntimeBound, resp.PoolMachinesOnline, resp.RuntimeAvailability)
	}

	var list []AgentResponse
	testutil.Call(t, testHandler.ListAgents, newRequest(http.MethodGet, "/api/agents", nil)).Want(http.StatusOK).JSON(&list)
	seen := 0
	for _, a := range list {
		switch a.ID {
		case agentID:
			seen++
			if a.PoolMachinesOnline != 2 || a.RuntimeAvailability != "online" {
				t.Fatalf("listed pooled agent machines=%d availability=%q, want 2/online", a.PoolMachinesOnline, a.RuntimeAvailability)
			}
		case idleID:
			seen++
			if a.PoolMachinesOnline != 0 || a.RuntimeAvailability != "offline" {
				t.Fatalf("listed idle pooled agent machines=%d availability=%q, want 0/offline", a.PoolMachinesOnline, a.RuntimeAvailability)
			}
		}
	}
	if seen != 2 {
		t.Fatalf("listed %d of the 2 pooled agents", seen)
	}

	// Bound agents report bound and no pool tool.
	boundID := dbfx.Agent(t, "Pooled fields bound "+uuid.NewString(), poolMachine(t, "Pooled fields bound rt", "claude", "none", testUserID, "online"))
	var bound AgentResponse
	testutil.Call(t, testHandler.GetAgent, withURLParam(newRequest(http.MethodGet, "/api/agents/"+boundID, nil), "id", boundID)).
		Want(http.StatusOK).JSON(&bound)
	if bound.PlacementMode != "bound" || bound.PoolProvider != nil || bound.PoolMachinesOnline != 0 {
		t.Fatalf("bound agent response = %q/%v/%d, want bound/nil/0", bound.PlacementMode, bound.PoolProvider, bound.PoolMachinesOnline)
	}
}

func TestPooledTaskResponseCarriesPlacement(t *testing.T) {
	requireHandlerDB(t)
	tool := pooledTestProvider()
	runtimeID := poolMachine(t, "Pooled placement rt", tool, "team", testUserID, "online")
	agentID := dbfx.Agent(t, "Pooled placement "+uuid.NewString(), "", testutil.Cols{
		"runtime_mode": "local", "placement_mode": "pooled", "pool_provider": tool,
	})
	from := uuid.NewString()
	movedID := dbfx.Task(t, agentID, testutil.Cols{
		"runtime_id": runtimeID, "issue_id": dbfx.Issue(t, "pooled placement moved"),
		"placement": testutil.Raw(`'{"rule":"team","placed_at":"2026-12-11T10:00:00Z","moved_from":"` + from +
			`","move_reason":"offline","pool_originator":"` + testUserID + `"}'::jsonb`),
	})
	plainID := dbfx.Task(t, agentID, testutil.Cols{"runtime_id": runtimeID, "issue_id": dbfx.Issue(t, "pooled placement none")})

	var tasks []map[string]json.RawMessage
	req := withURLParam(newRequest(http.MethodGet, "/api/agents/"+agentID+"/tasks", nil), "id", agentID)
	rec := testutil.Call(t, testHandler.ListAgentTasks, req).Want(http.StatusOK).JSON(&tasks)
	found := 0
	for _, task := range tasks {
		var id string
		json.Unmarshal(task["id"], &id)
		placement, ok := task["placement"]
		if !ok {
			t.Fatalf("task %s response has no placement field", id)
		}
		switch id {
		case movedID:
			found++
			var p map[string]any
			if err := json.Unmarshal(placement, &p); err != nil {
				t.Fatalf("decode placement %s: %v", placement, err)
			}
			if p["rule"] != "team" || p["placed_at"] != "2026-12-11T10:00:00Z" || p["moved_from"] != from || p["move_reason"] != "offline" {
				t.Fatalf("placement = %v", p)
			}
			if _, leaked := p["pool_originator"]; leaked {
				t.Fatalf("placement exposes pool_originator: %v", p)
			}
		case plainID:
			found++
			if string(placement) != "null" {
				t.Fatalf("task without placement = %s, want null", placement)
			}
		}
	}
	if found != 2 {
		t.Fatalf("found %d of 2 tasks in %s", found, rec.Text())
	}
}

func TestPooledClaimPayloadIgnoresRuntimeSkills(t *testing.T) {
	requireHandlerDB(t)
	ctx := context.Background()
	runtimeID := dbfx.Runtime(t, "Pooled skills laptop", testutil.Cols{
		"runtime_mode": "local",
		"provider":     "claude",
		"daemon_id":    "pool-skills-" + uuid.NewString(),
		"pool_role":    "team",
		"owner_id":     testUserID,
	})
	disabled := `[{"runtime_id":"` + runtimeID + `","provider":"claude","root":"provider","key":"local-only"}]`
	agentID := dbfx.Agent(t, "Pooled skills "+uuid.NewString(), "", testutil.Cols{
		"runtime_mode":            "local",
		"placement_mode":          "pooled",
		"pool_provider":           "claude",
		"disabled_runtime_skills": testutil.Raw("'" + disabled + "'::jsonb"),
	})
	taskID := dbfx.Task(t, agentID, testutil.Cols{
		"runtime_id": runtimeID,
		"issue_id":   dbfx.Issue(t, "pooled skills issue"),
		"placement":  testutil.Raw(`'{"rule":"team"}'::jsonb`),
	})

	task, err := testHandler.TaskService.ClaimTaskForRuntime(ctx, parseUUID(runtimeID))
	if err != nil || task == nil || uuidToString(task.ID) != taskID {
		t.Fatalf("claim = %+v, %v; want %s", task, err, taskID)
	}
	f := pooledDeliveryFixture{runtimeID: runtimeID}
	req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+runtimeID+"/tasks/claim", nil)
	resp, _, _, _, failure, err := testHandler.finalizeClaimDeliveryForTestWithRuntime(req, task, f.runtimeRow(t, ctx), runtimeID, testWorkspaceID)
	if err != nil || failure != nil {
		t.Fatalf("finalize = %+v, %v", failure, err)
	}
	if resp.Agent == nil || !resp.Agent.IgnoreRuntimeLocalSkills || len(resp.Agent.DisabledRuntimeSkills) != 0 {
		t.Fatalf("claim agent = %+v, want ignore_runtime_local_skills and no per-skill denylist", resp.Agent)
	}
	payload, _ := json.Marshal(resp.Agent)
	var wire map[string]any
	json.Unmarshal(payload, &wire)
	if wire["ignore_runtime_local_skills"] != true {
		t.Fatalf("claim wire = %s, want ignore_runtime_local_skills=true", payload)
	}
}

// captureAgentBroadcasts records every agent event payload for agentID.
func captureAgentBroadcasts(t *testing.T, agentID string) func() []AgentResponse {
	t.Helper()
	var mu sync.Mutex
	var got []AgentResponse
	for _, typ := range []string{protocol.EventAgentStatus, protocol.EventAgentArchived, protocol.EventAgentRestored} {
		testHandler.Bus.Subscribe(typ, func(e events.Event) {
			payload, ok := e.Payload.(map[string]any)
			if !ok {
				return
			}
			if a, ok := payload["agent"].(AgentResponse); ok && a.ID == agentID {
				mu.Lock()
				got = append(got, a)
				mu.Unlock()
			}
		})
	}
	return func() []AgentResponse {
		mu.Lock()
		defer mu.Unlock()
		return append([]AgentResponse(nil), got...)
	}
}

// pooledAgentWithOneMachine is a pooled agent with one online team machine.
func pooledAgentWithOneMachine(t *testing.T, name string) string {
	t.Helper()
	tool := pooledTestProvider()
	poolMachine(t, name+" team", tool, "team", testUserID, "online")
	return dbfx.Agent(t, name+" "+uuid.NewString(), "", testutil.Cols{
		"runtime_mode": "local", "placement_mode": "pooled", "pool_provider": tool,
	})
}

func assertNoViewerPresence(t *testing.T, broadcasts []AgentResponse) {
	t.Helper()
	if len(broadcasts) == 0 {
		t.Fatal("no agent broadcast captured")
	}
	for _, b := range broadcasts {
		if b.PoolMachinesOnline != 0 || b.RuntimeAvailability != "" {
			t.Fatalf("broadcast carries per-viewer presence: machines=%d availability=%q", b.PoolMachinesOnline, b.RuntimeAvailability)
		}
	}
}

func TestPooledAgentBroadcastOmitsViewerPresence(t *testing.T) {
	requireHandlerDB(t)
	agentID := pooledAgentWithOneMachine(t, "Pooled broadcast")
	broadcasts := captureAgentBroadcasts(t, agentID)

	var resp AgentResponse
	patchAgent(t, agentID, map[string]any{"description": "renamed"}).Want(http.StatusOK).JSON(&resp)
	if resp.PoolMachinesOnline != 1 || resp.RuntimeAvailability != "online" {
		t.Fatalf("update response machines=%d availability=%q, want 1/online", resp.PoolMachinesOnline, resp.RuntimeAvailability)
	}
	assertNoViewerPresence(t, broadcasts())
}

func TestPooledArchiveRestoreCarryPresence(t *testing.T) {
	requireHandlerDB(t)
	agentID := pooledAgentWithOneMachine(t, "Pooled archive")
	broadcasts := captureAgentBroadcasts(t, agentID)

	var archived AgentResponse
	req := withURLParam(newRequest(http.MethodPost, "/api/agents/"+agentID+"/archive", nil), "id", agentID)
	testutil.Call(t, testHandler.ArchiveAgent, req).Want(http.StatusOK).JSON(&archived)
	// Archived presence is "archived" on the client, as in the list.
	if archived.ArchivedAt == nil || archived.PoolMachinesOnline != 0 {
		t.Fatalf("archive response archived_at=%v machines=%d", archived.ArchivedAt, archived.PoolMachinesOnline)
	}

	var restored AgentResponse
	req = withURLParam(newRequest(http.MethodPost, "/api/agents/"+agentID+"/restore", nil), "id", agentID)
	testutil.Call(t, testHandler.RestoreAgent, req).Want(http.StatusOK).JSON(&restored)
	if restored.PoolMachinesOnline != 1 || restored.RuntimeAvailability != "online" {
		t.Fatalf("restore response machines=%d availability=%q, want 1/online", restored.PoolMachinesOnline, restored.RuntimeAvailability)
	}
	assertNoViewerPresence(t, broadcasts())
}

func TestPooledEnvUpdateBroadcastOmitsViewerPresence(t *testing.T) {
	requireHandlerDB(t)
	agentID := pooledAgentWithOneMachine(t, "Pooled env")
	broadcasts := captureAgentBroadcasts(t, agentID)

	req := withURLParam(newRequest(http.MethodPut, "/api/agents/"+agentID+"/env", map[string]any{
		"custom_env": map[string]string{"POOLED_ENV_TEST": "1"},
	}), "id", agentID)
	testutil.Call(t, testHandler.UpdateAgentEnv, req).Want(http.StatusOK)
	assertNoViewerPresence(t, broadcasts())
}
