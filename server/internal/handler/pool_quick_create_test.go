package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/agent"
)

// TestQuickCreatePooledAgentChecksPlacedRuntime: a pooled agent has no runtime
// until its quick-create is placed, so the per-runtime daemon gates run against
// the placed runtime and fail closed exactly as they do for a bound agent.
func TestQuickCreatePooledAgentChecksPlacedRuntime(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	suffix := time.Now().UnixNano()
	runtimeID := dbfx.Runtime(t, "pooled quick-create team server", testutil.Cols{
		"runtime_mode": "local",
		"provider":     "claude",
		"daemon_id":    fmt.Sprintf("pooled-qc-%d", suffix),
		"pool_role":    "team",
		"metadata":     testutil.Raw(`'{"cli_version":"0.0.1"}'::jsonb`),
	})
	agentID := dbfx.Agent(t, fmt.Sprintf("pooled quick-create agent %d", suffix), "", testutil.Cols{
		"placement_mode": "pooled",
		"pool_provider":  "claude",
	})
	countTasks := func() int {
		return dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE agent_id = $1`, agentID)
	}
	quickCreate := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		testHandler.QuickCreateIssue(w, newRequest("POST", "/api/issues/quick-create", map[string]any{
			"agent_id": agentID,
			"prompt":   "pooled quick-create",
		}))
		return w
	}

	w := quickCreate()
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("old daemon on the placed runtime: expected 422, got %d: %s", w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body["code"] != "daemon_version_unsupported" || body["runtime_id"] != runtimeID {
		t.Fatalf("refusal = %v, want daemon_version_unsupported naming the placed runtime %s", body, runtimeID)
	}
	if n := countTasks(); n != 0 {
		t.Fatalf("refused quick-create wrote %d task(s), want none", n)
	}

	dbfx.Exec(t, `UPDATE agent_runtime SET metadata = jsonb_build_object('cli_version', $1::text) WHERE id = $2`,
		agent.MinQuickCreateCLIVersion, runtimeID)
	w = quickCreate()
	if w.Code != http.StatusAccepted {
		t.Fatalf("supported daemon: expected 202, got %d: %s", w.Code, w.Body.String())
	}
	var placedOn string
	dbfx.QueryRow(t, `SELECT runtime_id::text FROM agent_task_queue WHERE agent_id = $1`, agentID).Scan(&placedOn)
	if placedOn != runtimeID {
		t.Fatalf("task runtime = %s, want %s", placedOn, runtimeID)
	}
	dbfx.Exec(t, `DELETE FROM agent_task_queue WHERE agent_id = $1`, agentID)
}
