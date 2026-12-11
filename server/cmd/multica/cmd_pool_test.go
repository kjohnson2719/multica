package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// poolTestServer records the method, path and JSON body of the last request.
func poolTestServer(t *testing.T) (method, path *string, body *map[string]any) {
	t.Helper()
	previousDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(previousDir) })

	var gotMethod, gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotBody = r.Method, r.URL.Path, nil
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "x"})
	}))
	t.Cleanup(srv.Close)

	redirectTestHome(t, t.TempDir())
	t.Setenv("MULTICA_SERVER_URL", srv.URL)
	t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
	t.Setenv("MULTICA_TOKEN", "test-token")
	t.Setenv("MULTICA_AGENT_ID", "")
	t.Setenv("MULTICA_TASK_ID", "")
	return &gotMethod, &gotPath, &gotBody
}

func poolCmd(t *testing.T, use string, flags map[string]string) *cobra.Command {
	t.Helper()
	cmd := &cobra.Command{Use: use}
	for _, name := range []string{"name", "runtime-id", "pool-provider", "output", "profile"} {
		cmd.Flags().String(name, "", "")
	}
	cmd.Flags().Int32("max-concurrent-tasks", 0, "")
	_ = cmd.Flags().Set("output", "json")
	for k, v := range flags {
		if err := cmd.Flags().Set(k, v); err != nil {
			t.Fatal(err)
		}
	}
	return cmd
}

func TestAgentCreatePooled(t *testing.T) {
	_, _, body := poolTestServer(t)
	if err := runAgentCreate(poolCmd(t, "create", map[string]string{"name": "Eng", "pool-provider": "claude"}), nil); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"name": "Eng", "placement_mode": "pooled", "pool_provider": "claude"}
	if !reflect.DeepEqual(*body, want) {
		t.Fatalf("body = %v, want %v", *body, want)
	}
}

func TestAgentCreateNeedsRuntimeOrPool(t *testing.T) {
	poolTestServer(t)
	for _, flags := range []map[string]string{
		{"name": "Eng"},
		{"name": "Eng", "runtime-id": "rt-1", "pool-provider": "claude"},
	} {
		if err := runAgentCreate(poolCmd(t, "create", flags), nil); err == nil {
			t.Errorf("create with %v: want error", flags)
		}
	}
}

func TestAgentUpdatePlacement(t *testing.T) {
	_, _, body := poolTestServer(t)
	for _, tc := range []struct {
		flags map[string]string
		want  map[string]any
	}{
		{map[string]string{"pool-provider": "claude"}, map[string]any{"placement_mode": "pooled", "pool_provider": "claude"}},
		{map[string]string{"runtime-id": "rt-1"}, map[string]any{"placement_mode": "bound", "runtime_id": "rt-1"}},
	} {
		if err := runAgentUpdate(poolCmd(t, "update", tc.flags), []string{"agent-1"}); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(*body, tc.want) {
			t.Errorf("flags %v: body = %v, want %v", tc.flags, *body, tc.want)
		}
	}
	err := runAgentUpdate(poolCmd(t, "update", map[string]string{"runtime-id": "rt-1", "pool-provider": "claude"}), []string{"agent-1"})
	if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("both flags: err = %v, want mutually exclusive", err)
	}
}

func TestRuntimePoolRole(t *testing.T) {
	method, path, body := poolTestServer(t)
	cmd := poolCmd(t, "pool-role", nil)
	if err := runRuntimePoolRole(cmd, []string{"rt-1", " Team "}); err != nil {
		t.Fatal(err)
	}
	if *method != http.MethodPatch || *path != "/api/runtimes/rt-1" || (*body)["pool_role"] != "team" {
		t.Fatalf("request = %s %s %v", *method, *path, *body)
	}
	*method = ""
	if err := runRuntimePoolRole(cmd, []string{"rt-1", "everyone"}); err == nil || *method != "" {
		t.Fatalf("invalid role: err = %v, request sent = %q", err, *method)
	}
}
