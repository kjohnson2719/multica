package handler

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/prhub"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestRequirePRHubReturns404WhenOff(t *testing.T) {
	h := &Handler{}
	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { called = true })
	rec := httptest.NewRecorder()
	h.RequirePRHub(next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/pull-requests", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("flag off: want 404, got %d", rec.Code)
	}
	if called {
		t.Fatal("wrapped handler ran while the flag was off")
	}

	withFeatureFlag(t, h, featureflags.PRHub, true)
	rec = httptest.NewRecorder()
	h.RequirePRHub(next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/pull-requests", nil))
	if rec.Code != http.StatusOK || !called {
		t.Fatalf("flag on: want handler to run with 200, got %d (called=%v)", rec.Code, called)
	}
}

func TestConfigExposesPRHubFlag(t *testing.T) {
	h := &Handler{}
	rec := httptest.NewRecorder()
	h.GetConfig(rec, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GetConfig: %d %s", rec.Code, rec.Body.String())
	}
	var cfg AppConfig
	if err := json.NewDecoder(rec.Body).Decode(&cfg); err != nil {
		t.Fatal(err)
	}
	on, published := cfg.FeatureFlags["pr_hub"]
	if !published || on {
		t.Fatalf("pr_hub: want published as false, got published=%v on=%v", published, on)
	}
}

func TestWebhookPullRequestReviewNotifiesHub(t *testing.T) {
	const secret = "pr-hub-secret"
	t.Setenv("GITHUB_WEBHOOK_SECRET", secret)

	type call struct {
		event string
		body  string
	}
	var got []call
	prHubNotifyHook = func(_ context.Context, event string, body []byte) {
		got = append(got, call{event, string(body)})
	}
	t.Cleanup(func() { prHubNotifyHook = nil })

	h := &Handler{PRHub: prhub.NewManager(nil, nil, nil)}
	const body = `{"action":"submitted"}`
	post := func() {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(body))
		req := httptest.NewRequest(http.MethodPost, "/api/webhooks/github", strings.NewReader(body))
		req.Header.Set("X-GitHub-Event", "pull_request_review")
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		rec := httptest.NewRecorder()
		h.HandleGitHubWebhook(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("webhook: want 202, got %d %s", rec.Code, rec.Body.String())
		}
	}

	post()
	if len(got) != 0 {
		t.Fatalf("flag off: hub was notified: %v", got)
	}

	withFeatureFlag(t, h, featureflags.PRHub, true)
	post()
	if len(got) != 1 || got[0] != (call{"pull_request_review", body}) {
		t.Fatalf("flag on: want one pull_request_review delivery with the posted body, got %v", got)
	}
}

// prHubFixture is a fresh workspace with the hub flag on, so list tests see
// only the rows they seed.
type prHubFixture struct {
	f      *testutil.Fixture
	ws     string
	wsUUID pgtype.UUID
}

func newPRHubFixture(t *testing.T, manager *prhub.Manager) *prHubFixture {
	t.Helper()
	f := testutil.New(testPool, testWorkspaceID, testUserID)
	f.WorkspaceID = f.Workspace(t, "PR hub list", "pr-hub-"+uuid.NewString()[:8], testutil.Cols{
		"issue_prefix": "ACM",
		"repos":        testutil.Raw(`'[{"url":"https://github.com/acme/api.git"},{"url":"git@github.com:acme/web.git"}]'::jsonb`),
	})
	f.Cleanup(t, `DELETE FROM pr_hub_pull_request WHERE workspace_id = $1`, f.WorkspaceID)
	f.Cleanup(t, `DELETE FROM pr_hub_hidden_repo WHERE workspace_id = $1`, f.WorkspaceID)
	// Registered in this order so the link rows (found through their PR rows,
	// which outlive the issues the test body deleted earlier) go first.
	f.Cleanup(t, `DELETE FROM github_pull_request WHERE workspace_id = $1`, f.WorkspaceID)
	f.Cleanup(t, `DELETE FROM issue_pull_request WHERE pull_request_id IN (SELECT id FROM github_pull_request WHERE workspace_id = $1)`, f.WorkspaceID)

	orig := testHandler.PRHub
	testHandler.PRHub = manager
	t.Cleanup(func() { testHandler.PRHub = orig })
	withFeatureFlag(t, testHandler, featureflags.PRHub, true)

	return &prHubFixture{f: f, ws: f.WorkspaceID, wsUUID: parseUUID(f.WorkspaceID)}
}

func (p *prHubFixture) seedPR(t *testing.T, repo string, number int, state, head, author string, updatedAgo time.Duration) {
	t.Helper()
	owner, name, _ := strings.Cut(repo, "/")
	p.f.Exec(t, `INSERT INTO pr_hub_pull_request
		(workspace_id, installation_id, repo_owner, repo_name, number, node_id, title, url, state,
		 author_login, author_type, head_ref, head_sha, base_ref, gh_created_at, gh_updated_at)
		VALUES ($1, 1, $2, $3, $4, 'node', $5, $6, $7, $8, 'User', $9, 'abc123', 'main', now() - interval '10 days', now() - $10::interval)`,
		p.ws, owner, name, number, fmt.Sprintf("PR %s#%d", repo, number),
		fmt.Sprintf("https://github.com/%s/pull/%d", repo, number), state, author, head,
		fmt.Sprintf("%d seconds", int(updatedAgo.Seconds())))
}

func (p *prHubFixture) list(t *testing.T, userID string) PRHubListResponse {
	t.Helper()
	req := newRequest(http.MethodGet, "/api/pull-requests", nil)
	req.Header.Set("X-Workspace-ID", p.ws)
	if userID != "" {
		req.Header.Set("X-User-ID", userID)
	}
	rec := httptest.NewRecorder()
	testHandler.ListPullRequests(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("ListPullRequests: %d %s", rec.Code, rec.Body.String())
	}
	var resp PRHubListResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestListPullRequests(t *testing.T) {
	p := newPRHubFixture(t, prhub.NewManager(nil, nil, nil))
	p.seedPR(t, "acme/api", 1, "open", "feature/old", "octocat", 3*time.Hour)
	p.seedPR(t, "acme/api", 2, "draft", "agent/atlas/acm-1-x", "octocat", 1*time.Hour)
	p.seedPR(t, "acme/api", 3, "merged", "feature/done", "octocat", 2*time.Hour)
	p.seedPR(t, "acme/web", 4, "open", "feature/web", "hubot", 2*time.Hour)
	p.seedPR(t, "acme/hidden", 5, "open", "feature/secret", "octocat", 30*time.Minute)
	p.seedPR(t, "other/lib", 6, "open", "feature/lib", "octocat", 4*time.Hour)
	p.f.Exec(t, `INSERT INTO pr_hub_hidden_repo (workspace_id, repo_owner, repo_name, hidden_by) VALUES ($1, 'acme', 'hidden', $2)`, p.ws, testUserID)

	runtime := p.f.Runtime(t, "hub runtime")
	p.f.Agent(t, "Atlas", runtime)

	issue := p.f.Issue(t, "Wire up the endpoint", testutil.Cols{"status": "in_progress"})
	var issueNumber int
	p.f.QueryRow(t, `SELECT number FROM issue WHERE id = $1`, issue).Scan(&issueNumber)
	var ghPR string
	p.f.QueryRow(t, `INSERT INTO github_pull_request
		(workspace_id, installation_id, repo_owner, repo_name, pr_number, title, state, html_url, pr_created_at, pr_updated_at)
		VALUES ($1, 1, 'acme', 'api', 2, 'PR acme/api#2', 'draft', 'https://github.com/acme/api/pull/2', now(), now())
		RETURNING id`, p.ws).Scan(&ghPR)
	p.f.Exec(t, `INSERT INTO issue_pull_request (issue_id, pull_request_id) VALUES ($1, $2)`, issue, ghPR)

	resp := p.list(t, "")

	var got []string
	byKey := map[string]PRHubPullItem{}
	for _, it := range resp.Items {
		key := fmt.Sprintf("%s#%d", it.Repo, it.Number)
		got = append(got, key)
		byKey[key] = it
	}
	// Open and draft rows of visible repos only, most recently updated first.
	want := []string{"acme/api#2", "acme/web#4", "acme/api#1", "other/lib#6"}
	if !slices.Equal(got, want) {
		t.Fatalf("items = %v, want %v", got, want)
	}

	draft := byKey["acme/api#2"]
	if !draft.Draft || draft.State != "draft" {
		t.Fatalf("draft row: draft=%v state=%q", draft.Draft, draft.State)
	}
	if len(draft.LinkedIssues) != 1 {
		t.Fatalf("linked_issues = %v, want one", draft.LinkedIssues)
	}
	if li := draft.LinkedIssues[0]; li.ID != issue || li.Identifier != fmt.Sprintf("ACM-%d", issueNumber) ||
		li.Title != "Wire up the endpoint" || li.Status != "in_progress" {
		t.Fatalf("linked issue = %+v", li)
	}
	if draft.AgentName == nil || *draft.AgentName != "Atlas" {
		t.Fatalf("agent_name = %v, want Atlas", draft.AgentName)
	}
	if byKey["acme/api#1"].AgentName != nil {
		t.Fatalf("human branch has agent_name %q", *byKey["acme/api#1"].AgentName)
	}
	if !byKey["acme/api#1"].RepoInWorkspace || !byKey["acme/web#4"].RepoInWorkspace {
		t.Fatal("registered repos (https .git and ssh forms) must report repo_in_workspace")
	}
	if byKey["other/lib#6"].RepoInWorkspace {
		t.Fatal("unregistered repo reported repo_in_workspace")
	}
	plain := byKey["acme/api#1"]
	if len(plain.LinkedIssues) != 0 || string(plain.Reviews) != "[]" || string(plain.ReviewRequests) != "[]" {
		t.Fatalf("empty collections must be [] not null: %+v", plain)
	}
	if resp.SyncedAt == nil {
		t.Fatal("synced_at is null with rows present")
	}
	if resp.StaleRepos == nil || len(resp.StaleRepos) != 0 {
		t.Fatalf("stale_repos = %v, want empty", resp.StaleRepos)
	}
}

func TestListPullRequestsEmptyWorkspaceSerializesArraysAndNulls(t *testing.T) {
	p := newPRHubFixture(t, prhub.NewManager(nil, nil, nil))
	req := newRequest(http.MethodGet, "/api/pull-requests", nil)
	req.Header.Set("X-Workspace-ID", p.ws)
	rec := httptest.NewRecorder()
	testHandler.ListPullRequests(rec, req)
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(rec.Body).Decode(&raw); err != nil {
		t.Fatal(err)
	}
	if string(raw["items"]) != "[]" || string(raw["stale_repos"]) != "[]" || string(raw["synced_at"]) != "null" || string(raw["pending"]) != "false" {
		t.Fatalf("empty body = %s", rec.Body.String())
	}
}

func TestListPullRequestsViewerLoginNullWithoutGitHub(t *testing.T) {
	p := newPRHubFixture(t, prhub.NewManager(nil, nil, nil))
	noGitHub := p.f.User(t, "No GitHub", "no-github-"+uuid.NewString()[:8]+"@example.test")
	withGitHub := p.f.User(t, "With GitHub", "with-github-"+uuid.NewString()[:8]+"@example.test", testutil.Cols{"github_login": "octocat"})

	if got := p.list(t, noGitHub).ViewerLogin; got != nil {
		t.Fatalf("viewer_login = %q, want null", *got)
	}
	if got := p.list(t, withGitHub).ViewerLogin; got == nil || *got != "octocat" {
		t.Fatalf("viewer_login = %v, want octocat", got)
	}
}

func TestListPullRequestsReportsStaleRepos(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	manager := prhub.NewManager(prhub.NewClient("1", key, "http://127.0.0.1:0", nil), testHandler.Queries, nil)
	p := newPRHubFixture(t, manager)
	manager.SetStaleForTesting(p.wsUUID, []prhub.RepoRef{{Owner: "acme", Name: "web"}, {Owner: "acme", Name: "api"}})
	t.Cleanup(func() { manager.SetStaleForTesting(p.wsUUID, nil) })

	got := p.list(t, "").StaleRepos
	if want := []string{"acme/api", "acme/web"}; !slices.Equal(got, want) {
		t.Fatalf("stale_repos = %v, want %v", got, want)
	}
}

func TestListPullRequestsBotModeLabelsUnmatchedAppPRs(t *testing.T) {
	t.Setenv("GITHUB_APP_SLUG", "acme-hub")
	p := newPRHubFixture(t, prhub.NewManager(nil, nil, nil))
	p.f.Exec(t, `UPDATE workspace SET settings = '{"agent_git_identity_mode":"bot"}'::jsonb WHERE id = $1`, p.ws)
	p.seedPR(t, "acme/api", 1, "open", "feature/by-bot", "acme-hub[bot]", time.Hour)
	p.seedPR(t, "acme/api", 2, "open", "feature/by-human", "octocat", 2*time.Hour)

	items := p.list(t, "").Items
	if items[0].AgentName == nil || *items[0].AgentName != "" {
		t.Fatalf("bot-authored PR agent_name = %v, want empty string", items[0].AgentName)
	}
	if items[1].AgentName != nil {
		t.Fatalf("human PR agent_name = %q, want null", *items[1].AgentName)
	}
}

func TestListPullRequestsLinkedIssuesSkipHiddenProjects(t *testing.T) {
	p := newPRHubFixture(t, prhub.NewManager(nil, nil, nil))
	p.seedPR(t, "acme/api", 7, "open", "feature/x", "octocat", time.Hour)
	outsider := p.f.User(t, "Outsider", "outsider-"+uuid.NewString()[:8]+"@example.test")
	insider := p.f.User(t, "Insider", "insider-"+uuid.NewString()[:8]+"@example.test")

	p.f.Member(t, p.ws, outsider, "member")
	p.f.Member(t, p.ws, insider, "member")
	secretProject := p.f.Project(t, "secret project", testutil.Cols{"visibility": "private"})
	p.f.InsertNoID(t, "project_member", testutil.Cols{"workspace_id": p.ws, "project_id": secretProject, "user_id": insider},
		"project_id = $1 AND user_id = $2", secretProject, insider)
	secretIssue := p.f.Issue(t, "Secret work", testutil.Cols{"project_id": secretProject})
	openIssue := p.f.Issue(t, "Open work")

	var ghPR string
	p.f.QueryRow(t, `INSERT INTO github_pull_request
		(workspace_id, installation_id, repo_owner, repo_name, pr_number, title, state, html_url, pr_created_at, pr_updated_at)
		VALUES ($1, 1, 'acme', 'api', 7, 'PR', 'open', 'https://github.com/acme/api/pull/7', now(), now())
		RETURNING id`, p.ws).Scan(&ghPR)
	for _, issue := range []string{secretIssue, openIssue} {
		p.f.Exec(t, `INSERT INTO issue_pull_request (issue_id, pull_request_id) VALUES ($1, $2)`, issue, ghPR)
	}

	linkedIDs := func(userID string) []string {
		items := p.list(t, userID).Items
		if len(items) != 1 {
			t.Fatalf("items = %d, want 1", len(items))
		}
		var ids []string
		for _, li := range items[0].LinkedIssues {
			ids = append(ids, li.ID)
		}
		return ids
	}
	if got := linkedIDs(outsider); !slices.Equal(got, []string{openIssue}) {
		t.Fatalf("outsider sees linked issues %v, want only %s", got, openIssue)
	}
	if got := linkedIDs(insider); len(got) != 2 {
		t.Fatalf("project member sees linked issues %v, want both", got)
	}
}

func TestAgentBranchNames(t *testing.T) {
	tests := []struct {
		name  string
		names []string
		want  map[string]string
	}{
		{"distinct agents", []string{"Atlas", "Code Bot"}, map[string]string{"atlas": "Atlas", "code-bot": "Code Bot"}},
		{"colliding names are unmapped", []string{"Atlas", "atlas", "Code Bot"}, map[string]string{"code-bot": "Code Bot"}},
		{"three-way collision stays unmapped", []string{"A B", "a-b", "A_B"}, map[string]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := agentBranchNames(tt.names); !maps.Equal(got, tt.want) {
				t.Fatalf("agentBranchNames(%v) = %v, want %v", tt.names, got, tt.want)
			}
		})
	}
}

func TestInsightsEndpointRepoScope(t *testing.T) {
	p := newPRHubFixture(t, prhub.NewManager(nil, nil, nil))
	// Anchor timestamps to the start of the current UTC week so the weekly
	// assertions hold on any day.
	now := time.Now().UTC()
	monday := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	monday = monday.AddDate(0, 0, -((int(monday.Weekday()) + 6) % 7))
	days := func(n int) time.Time { return now.Add(-time.Duration(n) * 24 * time.Hour) }
	var none time.Time

	seed := func(repo string, number int, state string, created, merged, reviewed time.Time) {
		owner, name, _ := strings.Cut(repo, "/")
		nullable := func(t time.Time) any {
			if t.IsZero() {
				return nil
			}
			return t
		}
		p.f.Exec(t, `INSERT INTO pr_hub_pull_request
			(workspace_id, installation_id, repo_owner, repo_name, number, node_id, title, url, state,
			 author_login, author_type, head_ref, head_sha, base_ref, gh_created_at, gh_updated_at, merged_at, first_review_at)
			VALUES ($1, 1, $2, $3, $4, 'node', 'PR', 'https://github.com/x/y/pull/1', $5,
			 'octocat', 'User', 'feature', 'abc123', 'main', $6, now(), $7, $8)`,
			p.ws, owner, name, number, state, created, nullable(merged), nullable(reviewed))
	}
	seed("acme/api", 1, "open", days(10), none, none)
	seed("acme/api", 2, "draft", monday, none, none)
	seed("acme/api", 3, "merged", monday, monday.Add(time.Hour), monday.Add(2*time.Hour))
	// Created before the weekly window, first reviewed this week: only its
	// review turnaround (80 days and 4 hours) counts.
	seed("acme/api", 4, "closed", monday.AddDate(0, 0, -80), none, monday.Add(4*time.Hour))
	seed("acme/web", 1, "open", days(12), none, none)
	seed("acme/web", 2, "open", days(13), none, none)
	seed("acme/web", 3, "open", days(90), none, none) // older than the weekly window
	seed("acme/web", 4, "merged", monday, monday.Add(time.Hour), monday.Add(6*time.Hour))

	get := func(query string) (int, PRHubInsightsResponse) {
		req := newRequest(http.MethodGet, "/api/pull-requests/insights"+query, nil)
		req.Header.Set("X-Workspace-ID", p.ws)
		rec := httptest.NewRecorder()
		testHandler.GetPullRequestInsights(rec, req)
		var resp PRHubInsightsResponse
		if rec.Code == http.StatusOK {
			if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
				t.Fatal(err)
			}
		}
		return rec.Code, resp
	}
	median := func(m *float64) float64 {
		if m == nil {
			t.Fatal("median_first_review_hours is null")
		}
		return *m
	}

	_, all := get("")
	if len(all.Weeks) != 8 || all.Headline.Open != 5 || all.Headline.Drafts != 1 || all.Headline.OpenOverWeek != 4 {
		t.Fatalf("workspace-wide headline = %+v (weeks %d)", all.Headline, len(all.Weeks))
	}
	cur := all.Weeks[7]
	if cur.Opened != 3 || cur.Merged != 2 || median(cur.MedianFirstReviewHours) != 6 {
		t.Fatalf("workspace-wide current week = %+v, want opened 3, merged 2, median 6", cur)
	}

	_, api := get("?repo=acme/api")
	if api.Headline.Open != 2 || api.Headline.Drafts != 1 || api.Headline.OpenOverWeek != 1 {
		t.Fatalf("acme/api headline = %+v", api.Headline)
	}
	cur = api.Weeks[7]
	if cur.Opened != 2 || cur.Merged != 1 || median(cur.MedianFirstReviewHours) != (2+float64(80*24+4))/2 {
		t.Fatalf("acme/api current week = %+v, want opened 2, merged 1, median 963", cur)
	}

	_, web := get("?repo=ACME/Web")
	if web.Headline.Open != 3 {
		t.Fatalf("repo filter is not case-insensitive: %+v", web.Headline)
	}
	cur = web.Weeks[7]
	if cur.Opened != 1 || cur.Merged != 1 || median(cur.MedianFirstReviewHours) != 6 {
		t.Fatalf("acme/web current week = %+v, want opened 1, merged 1, median 6", cur)
	}

	for _, bad := range []string{"?repo=acme", "?repo=/api", "?repo=acme/", "?repo=a/b/c"} {
		if code, _ := get(bad); code != http.StatusBadRequest {
			t.Fatalf("%s: status %d, want 400", bad, code)
		}
	}
}

func TestRefreshReturns202(t *testing.T) {
	p := newPRHubFixture(t, prhub.NewManager(nil, nil, nil))
	req := newRequest(http.MethodPost, "/api/pull-requests/refresh", nil)
	req.Header.Set("X-Workspace-ID", p.ws)
	rec := httptest.NewRecorder()
	testHandler.RefreshPullRequests(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d, want 202: %s", rec.Code, rec.Body.String())
	}
	var body map[string]bool
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	// A disabled manager has nothing to sweep.
	if pending, ok := body["pending"]; !ok || pending {
		t.Fatalf("body = %v, want pending:false", body)
	}
}
