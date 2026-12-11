package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// registerDaemonRuntimes registers daemonID with the given providers and
// returns runtime id by provider, deleting the rows when the test ends.
func registerDaemonRuntimes(t *testing.T, daemonID string, legacyIDs []string, providers ...string) map[string]string {
	t.Helper()
	runtimes := make([]map[string]any, 0, len(providers))
	for _, p := range providers {
		runtimes = append(runtimes, map[string]any{"name": "pool-register-" + p, "type": p, "version": "1.0.0", "status": "online"})
	}
	body := map[string]any{
		"workspace_id": testWorkspaceID,
		"daemon_id":    daemonID,
		"device_name":  "PoolRegisterMachine",
		"runtimes":     runtimes,
	}
	if len(legacyIDs) > 0 {
		body["legacy_daemon_ids"] = legacyIDs
	}
	var resp struct {
		Runtimes []struct {
			ID       string `json:"id"`
			Provider string `json:"provider"`
		} `json:"runtimes"`
	}
	testutil.Call(t, testHandler.DaemonRegister, newRequest(http.MethodPost, "/api/daemon/register", body)).Want(http.StatusOK).JSON(&resp)
	out := map[string]string{}
	for _, r := range resp.Runtimes {
		out[r.Provider] = r.ID
		id := r.ID
		t.Cleanup(func() { testPool.Exec(context.Background(), `DELETE FROM agent_runtime WHERE id = $1`, id) })
	}
	return out
}

// A tool newly installed on a machine that is in the pool joins with the
// machine's role; an existing row's role is never overwritten.
func TestDaemonRegisterNewToolInheritsMachinePoolRole(t *testing.T) {
	requireHandlerDB(t)
	daemonID := "pool-register-" + uuid.NewString()
	claude := dbfx.Runtime(t, "pool register claude", testutil.Cols{
		"daemon_id": daemonID, "runtime_mode": "local", "provider": "claude", "pool_role": "team",
	})

	got := registerDaemonRuntimes(t, daemonID, nil, "claude", "codex")
	if got["claude"] != claude {
		t.Fatalf("claude runtime = %s, want the existing row %s", got["claude"], claude)
	}
	if role := runtimePoolRole(t, got["codex"]); role != "team" {
		t.Fatalf("new codex runtime pool_role = %q, want team (the machine's role)", role)
	}

	// The owner takes one tool out of the pool; re-registering keeps that.
	dbfx.Exec(t, `UPDATE agent_runtime SET pool_role = 'none' WHERE id = $1`, claude)
	registerDaemonRuntimes(t, daemonID, nil, "claude", "codex")
	if role := runtimePoolRole(t, claude); role != "none" {
		t.Fatalf("existing claude runtime pool_role = %q after re-register, want none (never overwritten)", role)
	}
}

// The legacy hostname-keyed row's pool role survives its merge into the new
// UUID-keyed row.
func TestDaemonRegisterLegacyMergeCarriesPoolRole(t *testing.T) {
	requireHandlerDB(t)
	legacyID := "PoolLegacy-" + uuid.NewString()[:8] + ".local"
	legacy := dbfx.Runtime(t, "pool legacy runtime", testutil.Cols{
		"daemon_id": legacyID, "runtime_mode": "local", "provider": "claude", "pool_role": "personal",
		"status": "offline", "last_seen_at": testutil.Raw("now() - interval '1 hour'"),
	})

	got := registerDaemonRuntimes(t, uuid.NewString(), []string{legacyID}, "claude")
	if got["claude"] == legacy {
		t.Fatal("expected a new runtime row, got the legacy id back")
	}
	var legacyCount int
	dbfx.QueryRow(t, `SELECT count(*) FROM agent_runtime WHERE id = $1`, legacy).Scan(&legacyCount)
	if legacyCount != 0 {
		t.Fatal("legacy runtime row was not merged")
	}
	if role := runtimePoolRole(t, got["claude"]); role != "personal" {
		t.Fatalf("merged runtime pool_role = %q, want personal carried from the legacy row", role)
	}
}
