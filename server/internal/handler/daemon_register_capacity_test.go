package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// registerCapacityDaemon registers one claude runtime for daemonID through the
// owner credential path, with extra top-level body fields, and returns the
// response's first runtime.
func registerCapacityDaemon(t *testing.T, daemonID string, extra map[string]any) map[string]any {
	t.Helper()
	body := map[string]any{
		"workspace_id": testWorkspaceID,
		"daemon_id":    daemonID,
		"device_name":  "capacity-host",
		"runtimes": []map[string]any{
			{"name": "claude (capacity-host)", "type": "claude", "version": "1.0.0", "status": "online"},
			{"name": "codex (capacity-host)", "type": "codex", "version": "1.0.0", "status": "online"},
		},
	}
	for k, v := range extra {
		body[k] = v
	}
	var resp struct {
		Runtimes []map[string]any `json:"runtimes"`
	}
	req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/register", body)
	testutil.Call(t, testHandler.DaemonRegister, req).Want(http.StatusOK).JSON(&resp)
	if len(resp.Runtimes) == 0 {
		t.Fatalf("register returned no runtimes")
	}
	return resp.Runtimes[0]
}

func newCapacityDaemonID(t *testing.T) string {
	t.Helper()
	daemonID := "capacity-" + uuid.NewString()
	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM agent_runtime WHERE daemon_id = $1`, daemonID)
	})
	return daemonID
}

// daemonCapacities returns daemon_max_concurrent_tasks for every runtime row
// of daemonID (nil for NULL).
func daemonCapacities(t *testing.T, daemonID string) []*int32 {
	t.Helper()
	rows, err := testPool.Query(context.Background(),
		`SELECT daemon_max_concurrent_tasks FROM agent_runtime WHERE daemon_id = $1 ORDER BY provider`, daemonID)
	if err != nil {
		t.Fatalf("query capacities: %v", err)
	}
	defer rows.Close()
	var out []*int32
	for rows.Next() {
		var v *int32
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("scan capacity: %v", err)
		}
		out = append(out, v)
	}
	if len(out) == 0 {
		t.Fatalf("no runtime rows for daemon %s", daemonID)
	}
	return out
}

func TestRegisterReportsMaxConcurrent(t *testing.T) {
	requireHandlerDB(t)
	daemonID := newCapacityDaemonID(t)

	registerCapacityDaemon(t, daemonID, map[string]any{"max_concurrent_tasks": 7})
	for _, v := range daemonCapacities(t, daemonID) {
		if v == nil || *v != 7 {
			t.Fatalf("daemon_max_concurrent_tasks = %v, want 7", v)
		}
	}

	// A later registration reports the new limit.
	registerCapacityDaemon(t, daemonID, map[string]any{"max_concurrent_tasks": 3})
	for _, v := range daemonCapacities(t, daemonID) {
		if v == nil || *v != 3 {
			t.Fatalf("daemon_max_concurrent_tasks = %v after re-register, want 3", v)
		}
	}

	// An older daemon (no field) does not clear the last reported value.
	registerCapacityDaemon(t, daemonID, nil)
	for _, v := range daemonCapacities(t, daemonID) {
		if v == nil || *v != 3 {
			t.Fatalf("daemon_max_concurrent_tasks = %v after a register without the field, want 3", v)
		}
	}
}

func TestRegisterWithoutMaxConcurrentKeepsNull(t *testing.T) {
	requireHandlerDB(t)
	for name, extra := range map[string]map[string]any{
		"absent":   nil,
		"zero":     {"max_concurrent_tasks": 0},
		"negative": {"max_concurrent_tasks": -4},
	} {
		t.Run(name, func(t *testing.T) {
			daemonID := newCapacityDaemonID(t)
			registerCapacityDaemon(t, daemonID, extra)
			for _, v := range daemonCapacities(t, daemonID) {
				if v != nil {
					t.Fatalf("daemon_max_concurrent_tasks = %d, want NULL", *v)
				}
			}
		})
	}
}

// pool_role is the owner's choice, not the daemon's: re-registration (every
// daemon restart) must keep it.
func TestRegisterDoesNotResetPoolRole(t *testing.T) {
	requireHandlerDB(t)
	daemonID := newCapacityDaemonID(t)
	first := registerCapacityDaemon(t, daemonID, map[string]any{"max_concurrent_tasks": 5})
	if first["pool_role"] != "none" {
		t.Fatalf("new runtime pool_role = %v, want none", first["pool_role"])
	}
	dbfx.Exec(t, `UPDATE agent_runtime SET pool_role = 'team' WHERE daemon_id = $1`, daemonID)

	again := registerCapacityDaemon(t, daemonID, map[string]any{"max_concurrent_tasks": 5})
	if again["pool_role"] != "team" {
		t.Fatalf("re-registered runtime pool_role = %v in the response, want team", again["pool_role"])
	}
	var roles []string
	rows, err := testPool.Query(context.Background(), `SELECT pool_role FROM agent_runtime WHERE daemon_id = $1`, daemonID)
	if err != nil {
		t.Fatalf("query roles: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			t.Fatalf("scan: %v", err)
		}
		roles = append(roles, r)
	}
	if len(roles) != 2 || roles[0] != "team" || roles[1] != "team" {
		t.Fatalf("pool roles after re-register = %v, want [team team]", roles)
	}
}
