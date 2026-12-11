package main

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/realtime"
	dbfx "github.com/multica-ai/multica/server/internal/testutil"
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
