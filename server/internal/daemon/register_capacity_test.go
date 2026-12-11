package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newCapacityRegisterServer captures the raw body of every /api/daemon/register
// call and answers with one runtime per requested runtime.
func newCapacityRegisterServer(t *testing.T, bodies *[]map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/daemon/register":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			*bodies = append(*bodies, body)
			var resp RegisterResponse
			runtimes, _ := body["runtimes"].([]any)
			for range runtimes {
				resp.Runtimes = append(resp.Runtimes, Runtime{ID: "rt-1", Name: "n", Provider: "claude", Status: "online"})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
		case strings.HasSuffix(r.URL.Path, "/runtime-profiles"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(RuntimeProfilesResponse{WorkspaceID: "ws-1"})
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Both register payloads report the daemon's machine-wide task limit so the
// server can place pooled runs by free capacity.
func TestRegisterPayloadsReportMaxConcurrentTasks(t *testing.T) {
	t.Cleanup(stubAgentVersion(t))
	var bodies []map[string]any
	srv := newCapacityRegisterServer(t, &bodies)
	d := freshDaemon(srv.URL)
	d.profileLaunchSpecs = make(map[string]profileLaunchSpec)
	d.cfg.MaxConcurrentTasks = 13
	d.cfg.Agents = map[string]AgentEntry{
		"claude": {Path: "/usr/bin/true", Command: "claude"},
	}

	if _, _, _, err := d.registerRuntimesForWorkspaceLocked(context.Background(), "ws-1"); err != nil {
		t.Fatalf("registerRuntimesForWorkspaceLocked: %v", err)
	}
	if _, err := d.registerBuiltinRuntimesForWorkspaceLocked(context.Background(), "ws-1", []map[string]string{
		{"name": "Claude", "type": "claude", "version": "1.0.0", "status": "online"},
	}); err != nil {
		t.Fatalf("registerBuiltinRuntimesForWorkspaceLocked: %v", err)
	}

	if len(bodies) != 2 {
		t.Fatalf("register calls = %d, want 2", len(bodies))
	}
	for i, body := range bodies {
		// JSON numbers decode as float64.
		if got, ok := body["max_concurrent_tasks"].(float64); !ok || got != 13 {
			t.Fatalf("register call %d max_concurrent_tasks = %v, want 13", i, body["max_concurrent_tasks"])
		}
	}
}
