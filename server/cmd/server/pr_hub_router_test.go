package main

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/realtime"
	dbfx "github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/featureflag"
)

// TestListPullRequestsGuestForbidden assembles the real router: a guest is
// refused the hub list, while a member of the same workspace reaches it (404
// here only because the pr_hub flag is off by default).
func TestListPullRequestsGuestForbidden(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	f := dbfx.New(testPool, testWorkspaceID, testUserID)
	f.WorkspaceID = f.Workspace(t, "PR hub guest", "pr-hub-guest-"+uuid.NewString()[:8])
	f.Member(t, f.WorkspaceID, f.UserID, "guest")

	router, _ := NewRouterWithOptions(testPool, realtime.NewHub(), events.New(), analytics.NoopClient{}, nil, RouterOptions{})
	req := dbfx.JSONRequest(http.MethodGet, "/api/pull-requests", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("X-Workspace-ID", f.WorkspaceID)
	dbfx.Call(t, router.ServeHTTP, req).Want(http.StatusForbidden)

	f.Exec(t, `UPDATE member SET role = 'member' WHERE workspace_id = $1 AND user_id = $2`, f.WorkspaceID, f.UserID)
	req = dbfx.JSONRequest(http.MethodGet, "/api/pull-requests", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("X-Workspace-ID", f.WorkspaceID)
	dbfx.Call(t, router.ServeHTTP, req).Want(http.StatusNotFound)
}

// TestPRHubActionsRequireHumanActor assembles the real router with the hub
// flag on: an agent's task token is refused the link, create-issue and
// hand-off routes and the hidden-repo and saved-view writes, while the
// owner's own session reaches the handlers (404 on the pull request actions
// only because no pull request is synced).
func TestPRHubActionsRequireHumanActor(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	f := dbfx.New(testPool, testWorkspaceID, testUserID)
	f.WorkspaceID = f.Workspace(t, "PR hub actions", "pr-hub-actions-"+uuid.NewString()[:8])
	f.Member(t, f.WorkspaceID, f.UserID, "owner")
	runtimeID := f.Runtime(t, "PR hub actions")
	agentID := f.Agent(t, "PR hub actions", runtimeID)
	taskID := f.Task(t, agentID, dbfx.Cols{"runtime_id": runtimeID, "originator_user_id": f.UserID, "accountable_user_id": f.UserID})
	taskToken := "mat_" + uuid.NewString()
	f.InsertNoID(t, "task_token", dbfx.Cols{
		"token_hash": auth.HashToken(taskToken), "task_id": taskID, "agent_id": agentID,
		"workspace_id": f.WorkspaceID, "user_id": f.UserID,
		"expires_at": dbfx.Raw("now() + interval '1 hour'"),
	}, "token_hash = $1", auth.HashToken(taskToken))

	flags := featureflag.NewStaticProvider()
	flags.Set(featureflags.PRHub, featureflag.Rule{Default: true})
	router, _ := NewRouterWithOptions(testPool, realtime.NewHub(), events.New(), analytics.NoopClient{}, nil,
		RouterOptions{FeatureFlags: featureflag.NewService(flags)})

	// Each body is valid, so the owner's request gets as far as the PR lookup.
	bodies := map[string]map[string]string{
		"issues":  {"issue_id": uuid.NewString()},
		"issue":   {},
		"handoff": {"kind": "fix_checks", "agent_id": agentID},
	}
	for suffix, body := range bodies {
		path := "/api/pull-requests/acme/api/12/" + suffix
		for _, tc := range []struct {
			token string
			want  int
		}{{taskToken, http.StatusForbidden}, {testToken, http.StatusNotFound}} {
			req := dbfx.JSONRequest(http.MethodPost, path, body)
			req.Header.Set("Authorization", "Bearer "+tc.token)
			req.Header.Set("X-Workspace-ID", f.WorkspaceID)
			dbfx.Call(t, router.ServeHTTP, req).Want(tc.want)
		}
	}

	f.Cleanup(t, `DELETE FROM pr_hub_hidden_repo WHERE workspace_id = $1`, f.WorkspaceID)
	f.Cleanup(t, `DELETE FROM pr_hub_saved_view WHERE workspace_id = $1`, f.WorkspaceID)
	missingView := "/api/pull-requests/views/" + uuid.NewString()
	for _, w := range []struct {
		method, path string
		body         any
		owner        int
	}{
		{http.MethodPut, "/api/pull-requests/hidden-repos", map[string][]string{"repos": {"acme/api"}}, http.StatusOK},
		{http.MethodPost, "/api/pull-requests/views", map[string]any{"name": "Mine", "filters": map[string]any{}}, http.StatusCreated},
		{http.MethodPatch, missingView, map[string]any{"name": "Renamed"}, http.StatusNotFound},
		{http.MethodDelete, missingView, nil, http.StatusNotFound},
	} {
		for _, tc := range []struct {
			token string
			want  int
		}{{taskToken, http.StatusForbidden}, {testToken, w.owner}} {
			req := dbfx.JSONRequest(w.method, w.path, w.body)
			req.Header.Set("Authorization", "Bearer "+tc.token)
			req.Header.Set("X-Workspace-ID", f.WorkspaceID)
			dbfx.Call(t, router.ServeHTTP, req).Want(tc.want)
		}
	}
}
