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

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/featureflags"
	"github.com/multica-ai/multica/server/internal/prhub"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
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
	if !published || !on {
		t.Fatalf("pr_hub: want published as true by default, got published=%v on=%v", published, on)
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
	// inst is the GitHub installation bound to the workspace; seeded rows
	// carry it, since the hub lists only rows of bound installations.
	inst int64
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
	inst := 9_000_000_000 + time.Now().UnixNano()%1_000_000_000
	f.Exec(t, `INSERT INTO github_installation (workspace_id, installation_id, account_login, account_type)
		VALUES ($1, $2, 'acme', 'Organization')`, f.WorkspaceID, inst)
	f.Cleanup(t, `DELETE FROM github_installation WHERE workspace_id = $1`, f.WorkspaceID)
	// Registered in this order so the link rows (found through their PR rows,
	// which outlive the issues the test body deleted earlier) go first.
	f.Cleanup(t, `DELETE FROM github_pull_request WHERE workspace_id = $1`, f.WorkspaceID)
	f.Cleanup(t, `DELETE FROM issue_pull_request WHERE pull_request_id IN (SELECT id FROM github_pull_request WHERE workspace_id = $1)`, f.WorkspaceID)

	orig := testHandler.PRHub
	testHandler.PRHub = manager
	t.Cleanup(func() { testHandler.PRHub = orig })
	withFeatureFlag(t, testHandler, featureflags.PRHub, true)

	return &prHubFixture{f: f, ws: f.WorkspaceID, wsUUID: parseUUID(f.WorkspaceID), inst: inst}
}

func (p *prHubFixture) seedPR(t *testing.T, repo string, number int, state, head, author string, updatedAgo time.Duration) {
	t.Helper()
	owner, name, _ := strings.Cut(repo, "/")
	p.f.Exec(t, `INSERT INTO pr_hub_pull_request
		(workspace_id, installation_id, repo_owner, repo_name, number, node_id, title, url, state,
		 author_login, author_type, head_ref, head_sha, base_ref, gh_created_at, gh_updated_at)
		VALUES ($1, $11, $2, $3, $4, 'node', $5, $6, $7, $8, 'User', $9, 'abc123', 'main', now() - interval '10 days', now() - $10::interval)`,
		p.ws, owner, name, number, fmt.Sprintf("PR %s#%d", repo, number),
		fmt.Sprintf("https://github.com/%s/pull/%d", repo, number), state, author, head,
		fmt.Sprintf("%d seconds", int(updatedAgo.Seconds())), p.inst)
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

// insights reads the workspace-wide insights as the default test user.
func (p *prHubFixture) insights(t *testing.T) PRHubInsightsResponse {
	t.Helper()
	req := newRequest(http.MethodGet, "/api/pull-requests/insights", nil)
	req.Header.Set("X-Workspace-ID", p.ws)
	rec := httptest.NewRecorder()
	testHandler.GetPullRequestInsights(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GetPullRequestInsights: %d %s", rec.Code, rec.Body.String())
	}
	var resp PRHubInsightsResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

// A hidden repo is stored lowercase while rows keep GitHub's case, so hiding
// must match case-insensitively in both the list and insights.
func TestHiddenRepoMatchesMixedCaseRows(t *testing.T) {
	p := newPRHubFixture(t, prhub.NewManager(nil, nil, nil))
	p.f.Member(t, p.ws, testUserID, "owner")
	p.seedPR(t, "AcmeCorp/Api", 1, "open", "feature/a", "octocat", time.Hour)
	p.seedPR(t, "acme/web", 2, "open", "feature/b", "octocat", time.Hour)
	if rec := p.putHidden(testUserID, []string{"AcmeCorp/Api"}); rec.Code != http.StatusOK {
		t.Fatalf("PUT hidden-repos: %d %s", rec.Code, rec.Body.String())
	}
	if got := p.getHidden(t, p.ws); !slices.Equal(got, []string{"acmecorp/api"}) {
		t.Fatalf("hidden repos = %v, want [acmecorp/api]", got)
	}

	resp := p.list(t, "")
	if len(resp.Items) != 1 || resp.Items[0].Repo != "acme/web" {
		t.Fatalf("items = %+v, want only acme/web", resp.Items)
	}
	if in := p.insights(t); in.Headline.Open != 1 {
		t.Fatalf("insights open = %d, want 1 (hidden repo excluded)", in.Headline.Open)
	}
}

// Rows synced through an installation no longer bound to the workspace are
// left out of the list and insights.
func TestListPullRequestsSkipsUnboundInstallations(t *testing.T) {
	p := newPRHubFixture(t, prhub.NewManager(nil, nil, nil))
	p.seedPR(t, "acme/api", 1, "open", "feature/a", "octocat", time.Hour)
	p.seedPR(t, "acme/web", 2, "open", "feature/b", "octocat", time.Hour)
	p.f.Exec(t, `UPDATE pr_hub_pull_request SET installation_id = $2 WHERE workspace_id = $1 AND repo_name = 'web'`, p.ws, p.inst+1)

	resp := p.list(t, "")
	if len(resp.Items) != 1 || resp.Items[0].Repo != "acme/api" {
		t.Fatalf("items = %+v, want only acme/api", resp.Items)
	}
	if in := p.insights(t); in.Headline.Open != 1 {
		t.Fatalf("insights open = %d, want 1", in.Headline.Open)
	}

	// Unbinding the workspace's installation hides the rest.
	p.f.Exec(t, `DELETE FROM github_installation WHERE workspace_id = $1`, p.ws)
	if resp := p.list(t, ""); len(resp.Items) != 0 {
		t.Fatalf("items after unbinding = %+v, want none", resp.Items)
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
			VALUES ($1, $9, $2, $3, $4, 'node', 'PR', 'https://github.com/x/y/pull/1', $5,
			 'octocat', 'User', 'feature', 'abc123', 'main', $6, now(), $7, $8)`,
			p.ws, owner, name, number, state, created, nullable(merged), nullable(reviewed), p.inst)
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

// prHubCall runs a handler as userID in workspace ws with an optional JSON
// body and chi URL params, returning the recorder.
func prHubCall(h http.HandlerFunc, method, path, ws, userID string, body any, params map[string]string) *httptest.ResponseRecorder {
	req := newRequest(method, path, body)
	req.Header.Set("X-Workspace-ID", ws)
	req.Header.Set("X-User-ID", userID)
	if len(params) > 0 {
		// One route context holding every param: withURLParam replaces the
		// context on each call, so it keeps only the last.
		rctx := chi.NewRouteContext()
		for k, v := range params {
			rctx.URLParams.Add(k, v)
		}
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func (p *prHubFixture) putHidden(userID string, repos []string) *httptest.ResponseRecorder {
	return prHubCall(testHandler.ReplacePRHubHiddenRepos, http.MethodPut, "/api/pull-requests/hidden-repos", p.ws, userID, map[string]any{"repos": repos}, nil)
}

func (p *prHubFixture) getHidden(t *testing.T, ws string) []string {
	t.Helper()
	rec := prHubCall(testHandler.ListPRHubHiddenRepos, http.MethodGet, "/api/pull-requests/hidden-repos", ws, testUserID, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET hidden-repos: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Repos []string `json:"repos"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if resp.Repos == nil {
		t.Fatal("repos serialized as null")
	}
	return resp.Repos
}

// user adds a fresh user to the fixture workspace with the given role.
func (p *prHubFixture) user(t *testing.T, role string) string {
	t.Helper()
	id := p.f.User(t, "Hub "+role, role+"-"+uuid.NewString()[:8]+"@example.test")
	p.f.Member(t, p.ws, id, role)
	return id
}

func TestHiddenReposRequireAdmin(t *testing.T) {
	p := newPRHubFixture(t, prhub.NewManager(nil, nil, nil))
	member := p.user(t, "member")
	admin := p.user(t, "admin")
	// getHidden reads as the default test user, who must belong to the workspace.
	p.f.Member(t, p.ws, testUserID, "owner")

	if rec := p.putHidden(member, []string{"acme/api"}); rec.Code != http.StatusForbidden {
		t.Fatalf("member PUT: %d, want 403", rec.Code)
	}
	if got := p.getHidden(t, p.ws); len(got) != 0 {
		t.Fatalf("member PUT changed the set: %v", got)
	}

	rec := p.putHidden(admin, []string{"Acme/Web", "acme/api", "acme/web"})
	if rec.Code != http.StatusOK {
		t.Fatalf("admin PUT: %d %s", rec.Code, rec.Body.String())
	}
	want := []string{"acme/api", "acme/web"}
	var put struct {
		Repos []string `json:"repos"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&put); err != nil || !slices.Equal(put.Repos, want) {
		t.Fatalf("PUT response = %v (%v), want %v", put.Repos, err, want)
	}
	if got := p.getHidden(t, p.ws); !slices.Equal(got, want) {
		t.Fatalf("GET after PUT = %v, want %v (lowercased, deduped, sorted)", got, want)
	}
	// Replacing again drops what is no longer listed.
	if rec := p.putHidden(admin, []string{"acme/web"}); rec.Code != http.StatusOK {
		t.Fatalf("second PUT: %d", rec.Code)
	}
	if got := p.getHidden(t, p.ws); !slices.Equal(got, []string{"acme/web"}) {
		t.Fatalf("GET after replace = %v", got)
	}
	if rec := p.putHidden(admin, []string{}); rec.Code != http.StatusOK {
		t.Fatalf("clearing PUT: %d", rec.Code)
	}
	if got := p.getHidden(t, p.ws); len(got) != 0 {
		t.Fatalf("set not cleared: %v", got)
	}
}

func TestHiddenReposValidateInput(t *testing.T) {
	p := newPRHubFixture(t, prhub.NewManager(nil, nil, nil))
	admin := p.user(t, "admin")
	p.f.Member(t, p.ws, testUserID, "owner")
	for _, bad := range [][]string{{"acme"}, {"acme/"}, {"a/b/c"}, {"ac me/api"}, {""}} {
		if rec := p.putHidden(admin, bad); rec.Code != http.StatusBadRequest {
			t.Fatalf("%v: %d, want 400", bad, rec.Code)
		}
	}
	tooMany := make([]string, 501)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("acme/repo-%d", i)
	}
	if rec := p.putHidden(admin, tooMany); rec.Code != http.StatusBadRequest {
		t.Fatalf("501 repos: %d, want 400", rec.Code)
	}
	if got := p.getHidden(t, p.ws); len(got) != 0 {
		t.Fatalf("rejected PUTs stored %v", got)
	}
}

func TestHiddenReposAreWorkspaceScoped(t *testing.T) {
	a := newPRHubFixture(t, prhub.NewManager(nil, nil, nil))
	b := newPRHubFixture(t, prhub.NewManager(nil, nil, nil))
	adminA := a.user(t, "admin")
	adminB := b.user(t, "admin")
	b.f.Member(t, b.ws, testUserID, "owner")

	if rec := b.putHidden(adminB, []string{"acme/web"}); rec.Code != http.StatusOK {
		t.Fatalf("B PUT: %d", rec.Code)
	}
	if rec := a.putHidden(adminA, []string{"acme/api"}); rec.Code != http.StatusOK {
		t.Fatalf("A PUT: %d", rec.Code)
	}
	if got := b.getHidden(t, b.ws); !slices.Equal(got, []string{"acme/web"}) {
		t.Fatalf("hiding in A changed B's set: %v", got)
	}
	if rec := a.putHidden(adminA, []string{}); rec.Code != http.StatusOK {
		t.Fatalf("A clear: %d", rec.Code)
	}
	if got := b.getHidden(t, b.ws); !slices.Equal(got, []string{"acme/web"}) {
		t.Fatalf("clearing A changed B's set: %v", got)
	}
}

func (p *prHubFixture) viewCall(h http.HandlerFunc, method, userID string, body any, viewID string) *httptest.ResponseRecorder {
	params := map[string]string{}
	path := "/api/pull-requests/views"
	if viewID != "" {
		params["viewId"] = viewID
		path += "/" + viewID
	}
	return prHubCall(h, method, path, p.ws, userID, body, params)
}

func (p *prHubFixture) createView(t *testing.T, userID, name string) map[string]any {
	t.Helper()
	rec := p.viewCall(testHandler.CreatePRHubSavedView, http.MethodPost, userID,
		map[string]any{"name": name, "filters": map[string]string{"author": "octocat"}}, "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("create view: %d %s", rec.Code, rec.Body.String())
	}
	var v map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestSavedViewOwnership(t *testing.T) {
	p := newPRHubFixture(t, prhub.NewManager(nil, nil, nil))
	p.f.Cleanup(t, `DELETE FROM pr_hub_saved_view WHERE workspace_id = $1`, p.ws)
	owner := p.user(t, "member")
	other := p.user(t, "member")
	admin := p.user(t, "admin")

	mine := p.createView(t, owner, "  Mine  ")
	id := mine["id"].(string)
	if mine["name"] != "Mine" || mine["created_by"] != owner || mine["position"].(float64) != 0 {
		t.Fatalf("created view = %v", mine)
	}
	second := p.createView(t, owner, "Second")
	if second["position"].(float64) != 1 {
		t.Fatalf("second position = %v, want 1", second["position"])
	}

	rec := p.viewCall(testHandler.UpdatePRHubSavedView, http.MethodPatch, owner,
		map[string]any{"name": "Renamed", "filters": map[string]string{"status": "open"}}, id)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner PATCH: %d %s", rec.Code, rec.Body.String())
	}
	var patched map[string]any
	json.NewDecoder(rec.Body).Decode(&patched)
	if patched["name"] != "Renamed" || patched["filters"].(map[string]any)["status"] != "open" {
		t.Fatalf("patched view = %v", patched)
	}

	if rec := p.viewCall(testHandler.UpdatePRHubSavedView, http.MethodPatch, other, map[string]any{"name": "Hijack"}, id); rec.Code != http.StatusForbidden {
		t.Fatalf("other member PATCH: %d, want 403", rec.Code)
	}
	readView := func() map[string]any {
		t.Helper()
		list := p.viewCall(testHandler.ListPRHubSavedViews, http.MethodGet, other, nil, "")
		var resp struct {
			Views []map[string]any `json:"views"`
		}
		json.NewDecoder(list.Body).Decode(&resp)
		for _, v := range resp.Views {
			if v["id"] == id {
				return v
			}
		}
		t.Fatalf("view %s missing from %v", id, resp.Views)
		return nil
	}
	if v := readView(); v["name"] != "Renamed" || v["filters"].(map[string]any)["status"] != "open" {
		t.Fatalf("forbidden PATCH changed the view: %v", v)
	}
	// An admin may edit another member's view; omitted fields stay as stored.
	rec = p.viewCall(testHandler.UpdatePRHubSavedView, http.MethodPatch, admin, map[string]any{"position": 5}, id)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin position PATCH: %d %s", rec.Code, rec.Body.String())
	}
	if v := readView(); v["position"].(float64) != 5 || v["name"] != "Renamed" || v["filters"].(map[string]any)["status"] != "open" {
		t.Fatalf("position-only PATCH = %v, want position 5 with name and filters kept", v)
	}
	rec = p.viewCall(testHandler.UpdatePRHubSavedView, http.MethodPatch, admin,
		map[string]any{"name": "Admin edit", "filters": map[string]string{"q": "fix"}}, id)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin PATCH: %d %s", rec.Code, rec.Body.String())
	}
	if v := readView(); v["name"] != "Admin edit" || v["position"].(float64) != 5 || v["filters"].(map[string]any)["q"] != "fix" || v["created_by"] != owner {
		t.Fatalf("admin PATCH = %v", v)
	}
	if rec := p.viewCall(testHandler.DeletePRHubSavedView, http.MethodDelete, other, nil, id); rec.Code != http.StatusForbidden {
		t.Fatalf("other member DELETE: %d, want 403", rec.Code)
	}
	if rec := p.viewCall(testHandler.DeletePRHubSavedView, http.MethodDelete, admin, nil, id); rec.Code != http.StatusNoContent {
		t.Fatalf("admin DELETE: %d, want 204", rec.Code)
	}
	if rec := p.viewCall(testHandler.DeletePRHubSavedView, http.MethodDelete, admin, nil, id); rec.Code != http.StatusNotFound {
		t.Fatalf("repeat DELETE: %d, want 404", rec.Code)
	}

	list := p.viewCall(testHandler.ListPRHubSavedViews, http.MethodGet, other, nil, "")
	var resp struct {
		Views []map[string]any `json:"views"`
	}
	json.NewDecoder(list.Body).Decode(&resp)
	if len(resp.Views) != 1 || resp.Views[0]["name"] != "Second" {
		t.Fatalf("views after delete = %v", resp.Views)
	}
}

func TestSavedViewIsWorkspaceScoped(t *testing.T) {
	a := newPRHubFixture(t, prhub.NewManager(nil, nil, nil))
	b := newPRHubFixture(t, prhub.NewManager(nil, nil, nil))
	a.f.Cleanup(t, `DELETE FROM pr_hub_saved_view WHERE workspace_id = $1`, a.ws)
	adminA := a.user(t, "admin")
	adminB := b.user(t, "admin")
	id := a.createView(t, adminA, "A view")["id"].(string)

	if rec := b.viewCall(testHandler.DeletePRHubSavedView, http.MethodDelete, adminB, nil, id); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-workspace DELETE: %d, want 404", rec.Code)
	}
	if rec := b.viewCall(testHandler.UpdatePRHubSavedView, http.MethodPatch, adminB, map[string]any{"name": "x"}, id); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-workspace PATCH: %d, want 404", rec.Code)
	}
	if rec := b.viewCall(testHandler.DeletePRHubSavedView, http.MethodDelete, adminB, nil, "not-a-uuid"); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad id: %d, want 400", rec.Code)
	}
}

func TestSavedViewRejectsUnknownFilterKeys(t *testing.T) {
	p := newPRHubFixture(t, prhub.NewManager(nil, nil, nil))
	p.f.Cleanup(t, `DELETE FROM pr_hub_saved_view WHERE workspace_id = $1`, p.ws)
	member := p.user(t, "member")
	good := p.createView(t, member, "Good")["id"].(string)

	long := strings.Repeat("x", 201)
	for name, filters := range map[string]any{
		"unknown key":   map[string]any{"colour": "red"},
		"non-string":    map[string]any{"author": 5},
		"too long":      map[string]any{"q": long},
		"not an object": []string{"author"},
	} {
		rec := p.viewCall(testHandler.CreatePRHubSavedView, http.MethodPost, member, map[string]any{"name": "Bad", "filters": filters}, "")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("create with %s: %d, want 400", name, rec.Code)
		}
		rec = p.viewCall(testHandler.UpdatePRHubSavedView, http.MethodPatch, member, map[string]any{"filters": filters}, good)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("patch with %s: %d, want 400", name, rec.Code)
		}
	}
	for _, name := range []string{"", "   ", strings.Repeat("n", 61)} {
		rec := p.viewCall(testHandler.CreatePRHubSavedView, http.MethodPost, member, map[string]any{"name": name, "filters": map[string]string{}}, "")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("name %q: %d, want 400", name, rec.Code)
		}
	}
}

func TestPRHubWriteBodiesAreSizeCapped(t *testing.T) {
	p := newPRHubFixture(t, prhub.NewManager(nil, nil, nil))
	p.f.Cleanup(t, `DELETE FROM pr_hub_saved_view WHERE workspace_id = $1`, p.ws)
	admin := p.user(t, "admin")
	view := p.createView(t, admin, "Capped")["id"].(string)
	p.f.Member(t, p.ws, testUserID, "owner")
	// Every body is valid under all other rules (the padding sits in an
	// ignored field), so only the size cap can reject it.
	pad := strings.Repeat("x", 70<<10)

	rec := prHubCall(testHandler.ReplacePRHubHiddenRepos, http.MethodPut, "/api/pull-requests/hidden-repos", p.ws, admin,
		map[string]any{"repos": []string{"acme/api"}, "pad": pad}, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized PUT hidden-repos: %d, want 400", rec.Code)
	}
	if got := p.getHidden(t, p.ws); len(got) != 0 {
		t.Fatalf("oversized PUT stored %v", got)
	}
	rec = p.viewCall(testHandler.CreatePRHubSavedView, http.MethodPost, admin,
		map[string]any{"name": "Ok", "filters": map[string]string{"q": "fix"}, "pad": pad}, "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized POST view: %d, want 400", rec.Code)
	}
	rec = p.viewCall(testHandler.UpdatePRHubSavedView, http.MethodPatch, admin,
		map[string]any{"name": "Renamed", "pad": pad}, view)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized PATCH view: %d, want 400", rec.Code)
	}
}

// ── Link, create issue and hand off ─────────────────────────────────────────

// newPRHubActionFixture is a hub fixture whose default test user owns the
// workspace, with acme/api #12 synced into the hub.
func newPRHubActionFixture(t *testing.T) *prHubFixture {
	t.Helper()
	p := newPRHubFixture(t, prhub.NewManager(nil, nil, nil))
	p.f.Member(t, p.ws, testUserID, "owner")
	p.seedPR(t, "acme/api", 12, "open", "feature/fix-login", "octocat", time.Hour)
	return p
}

// prAction posts to /api/pull-requests/{owner}/{repo}/{number}/<suffix>.
func (p *prHubFixture) prAction(h http.HandlerFunc, owner, repo, number, suffix string, body any) *httptest.ResponseRecorder {
	path := "/api/pull-requests/" + owner + "/" + repo + "/" + number + "/" + suffix
	return prHubCall(h, http.MethodPost, path, p.ws, testUserID, body,
		map[string]string{"owner": owner, "repo": repo, "number": number})
}

// mirrorRows returns the ids of the workspace's github_pull_request rows for
// acme/api #number.
func (p *prHubFixture) mirrorRows(t *testing.T, number int) []string {
	t.Helper()
	rows, err := testPool.Query(context.Background(), `SELECT id FROM github_pull_request
		WHERE workspace_id = $1 AND repo_owner = 'acme' AND repo_name = 'api' AND pr_number = $2`, p.ws, number)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func (p *prHubFixture) linked(t *testing.T, issueID, prID string) bool {
	t.Helper()
	return p.f.Count(t, `SELECT count(*) FROM issue_pull_request WHERE issue_id = $1 AND pull_request_id = $2`, issueID, prID) == 1
}

func (p *prHubFixture) issueCount(t *testing.T) int {
	t.Helper()
	return p.f.Count(t, `SELECT count(*) FROM issue WHERE workspace_id = $1`, p.ws)
}

func (p *prHubFixture) agent(t *testing.T) string {
	t.Helper()
	return p.f.Agent(t, "Atlas", p.f.Runtime(t, "hub runtime"))
}

func decodePRHubJSON(t *testing.T, rec *httptest.ResponseRecorder, dst any) {
	t.Helper()
	if err := json.NewDecoder(rec.Body).Decode(dst); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
}

func TestLinkCreatesMirrorRowWhenMissing(t *testing.T) {
	p := newPRHubActionFixture(t)
	issue := p.f.Issue(t, "Login bug")
	if ids := p.mirrorRows(t, 12); len(ids) != 0 {
		t.Fatalf("precondition: mirror rows %v", ids)
	}

	// Owner and repo match the hub row case-insensitively.
	rec := p.prAction(testHandler.LinkPullRequestIssue, "Acme", "API", "12", "issues", map[string]string{"issue_id": issue})
	if rec.Code != http.StatusOK {
		t.Fatalf("link: %d %s", rec.Code, rec.Body.String())
	}
	var body map[string]string
	decodePRHubJSON(t, rec, &body)

	ids := p.mirrorRows(t, 12)
	if len(ids) != 1 {
		t.Fatalf("mirror rows = %v, want one", ids)
	}
	if body["issue_id"] != issue || body["pull_request_id"] != ids[0] {
		t.Fatalf("body = %v, want issue %s and pull request %s", body, issue, ids[0])
	}
	var state, branch, url string
	var installation int64
	p.f.QueryRow(t, `SELECT state, branch, html_url, installation_id FROM github_pull_request WHERE id = $1`, ids[0]).
		Scan(&state, &branch, &url, &installation)
	if state != "open" || branch != "feature/fix-login" || url != "https://github.com/acme/api/pull/12" || installation != p.inst {
		t.Fatalf("mirror row = state %q branch %q url %q installation %d", state, branch, url, installation)
	}
	if !p.linked(t, issue, ids[0]) {
		t.Fatal("issue_pull_request link missing")
	}
	var linkedBy string
	p.f.QueryRow(t, `SELECT linked_by_type FROM issue_pull_request WHERE issue_id = $1`, issue).Scan(&linkedBy)
	if linkedBy != "member" {
		t.Fatalf("linked_by_type = %q, want member", linkedBy)
	}
}

func TestLinkUsesExistingMirrorRow(t *testing.T) {
	p := newPRHubActionFixture(t)
	issue := p.f.Issue(t, "Login bug")
	var existing string
	p.f.QueryRow(t, `INSERT INTO github_pull_request
		(workspace_id, installation_id, repo_owner, repo_name, pr_number, title, state, html_url, pr_created_at, pr_updated_at)
		VALUES ($1, 1, 'acme', 'api', 12, 'PR', 'open', 'https://github.com/acme/api/pull/12', now(), now())
		RETURNING id`, p.ws).Scan(&existing)

	// Linking the same pair twice is idempotent.
	for i := 1; i <= 2; i++ {
		rec := p.prAction(testHandler.LinkPullRequestIssue, "acme", "api", "12", "issues", map[string]string{"issue_id": issue})
		if rec.Code != http.StatusOK {
			t.Fatalf("link #%d: %d %s", i, rec.Code, rec.Body.String())
		}
		var body map[string]string
		decodePRHubJSON(t, rec, &body)
		if body["pull_request_id"] != existing {
			t.Fatalf("link #%d pull_request_id = %s, want existing %s", i, body["pull_request_id"], existing)
		}
	}
	if ids := p.mirrorRows(t, 12); !slices.Equal(ids, []string{existing}) {
		t.Fatalf("mirror rows = %v, want only %s", ids, existing)
	}
	if !p.linked(t, issue, existing) {
		t.Fatal("issue_pull_request link missing")
	}
}

func TestLinkRejectsBadInput(t *testing.T) {
	p := newPRHubActionFixture(t)
	issue := p.f.Issue(t, "Login bug")
	other := newPRHubFixture(t, prhub.NewManager(nil, nil, nil))
	foreignIssue := other.f.Issue(t, "Elsewhere")

	cases := []struct {
		name, number string
		body         any
		want         int
	}{
		{"number not a number", "abc", map[string]string{"issue_id": issue}, http.StatusBadRequest},
		{"number not positive", "0", map[string]string{"issue_id": issue}, http.StatusBadRequest},
		{"pull request not in hub", "99", map[string]string{"issue_id": issue}, http.StatusNotFound},
		{"issue id not a uuid", "12", map[string]string{"issue_id": "nope"}, http.StatusBadRequest},
		{"issue from another workspace", "12", map[string]string{"issue_id": foreignIssue}, http.StatusNotFound},
	}
	for _, tc := range cases {
		rec := p.prAction(testHandler.LinkPullRequestIssue, "acme", "api", tc.number, "issues", tc.body)
		if rec.Code != tc.want {
			t.Errorf("%s: %d, want %d (%s)", tc.name, rec.Code, tc.want, rec.Body.String())
		}
	}
	if ids := p.mirrorRows(t, 12); len(ids) != 0 {
		t.Fatalf("rejected links wrote mirror rows %v", ids)
	}
}

func TestCreateIssueFromPullRequest(t *testing.T) {
	p := newPRHubActionFixture(t)
	rec := p.prAction(testHandler.CreateIssueFromPullRequest, "acme", "api", "12", "issue", map[string]any{})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var issue IssueResponse
	decodePRHubJSON(t, rec, &issue)
	if issue.Title != "PR acme/api#12" || issue.Description == nil || *issue.Description != "https://github.com/acme/api/pull/12" {
		t.Fatalf("issue title %q description %v", issue.Title, issue.Description)
	}
	if issue.Status != "todo" || issue.AssigneeID != nil || issue.AssigneeType != nil {
		t.Fatalf("issue status %q assignee %v/%v, want todo and unassigned", issue.Status, issue.AssigneeType, issue.AssigneeID)
	}
	ids := p.mirrorRows(t, 12)
	if len(ids) != 1 || !p.linked(t, issue.ID, ids[0]) {
		t.Fatalf("issue %s not linked to mirror rows %v", issue.ID, ids)
	}
}

func TestHandoffCreatesAssignedTodoIssue(t *testing.T) {
	p := newPRHubActionFixture(t)
	agentID := p.agent(t)

	rec := p.prAction(testHandler.HandOffPullRequest, "acme", "api", "12", "handoff",
		map[string]string{"kind": "fix_checks", "agent_id": agentID})
	if rec.Code != http.StatusCreated {
		t.Fatalf("handoff: %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Issue          IssueResponse `json:"issue"`
		AssignedTaskID *string       `json:"assigned_task_id"`
	}
	decodePRHubJSON(t, rec, &body)
	issue := body.Issue
	if issue.Title != "Fix failing checks on acme/api #12" {
		t.Fatalf("title = %q", issue.Title)
	}
	if issue.Description == nil {
		t.Fatal("description is null")
	}
	for _, want := range []string{
		"https://github.com/acme/api/pull/12",
		"Head branch: feature/fix-login",
		"Checks: failing",
		"Check out this PR with `gh pr checkout 12 -R acme/api` and push your fixes to its existing branch. Do not open a new pull request.",
	} {
		if !strings.Contains(*issue.Description, want) {
			t.Fatalf("description %q lacks %q", *issue.Description, want)
		}
	}
	if issue.Status != "todo" {
		t.Fatalf("status = %q, want todo", issue.Status)
	}
	if issue.AssigneeType == nil || *issue.AssigneeType != "agent" || issue.AssigneeID == nil || *issue.AssigneeID != agentID {
		t.Fatalf("assignee = %v/%v, want agent %s", issue.AssigneeType, issue.AssigneeID, agentID)
	}
	if body.AssignedTaskID == nil {
		t.Fatal("assigned_task_id is null: no task was enqueued")
	}
	if n := p.f.Count(t, `SELECT count(*) FROM agent_task_queue WHERE id = $1 AND issue_id = $2 AND agent_id = $3`,
		*body.AssignedTaskID, issue.ID, agentID); n != 1 {
		t.Fatalf("assigned task %s not queued for the issue and agent", *body.AssignedTaskID)
	}
	ids := p.mirrorRows(t, 12)
	if len(ids) != 1 || !p.linked(t, issue.ID, ids[0]) {
		t.Fatalf("issue %s not linked to mirror rows %v", issue.ID, ids)
	}
}

func TestHandoffRejectsRepoNotInWorkspace(t *testing.T) {
	p := newPRHubActionFixture(t)
	p.seedPR(t, "other/lib", 3, "open", "feature/lib", "octocat", time.Hour)
	agentID := p.agent(t)
	before := p.issueCount(t)

	rec := p.prAction(testHandler.HandOffPullRequest, "other", "lib", "3", "handoff",
		map[string]string{"kind": "fix_checks", "agent_id": agentID})
	if rec.Code != http.StatusConflict {
		t.Fatalf("handoff: %d, want 409 (%s)", rec.Code, rec.Body.String())
	}
	var body map[string]any
	decodePRHubJSON(t, rec, &body)
	if body["code"] != "repo_not_in_workspace" {
		t.Fatalf("body = %v, want code repo_not_in_workspace", body)
	}
	if after := p.issueCount(t); after != before {
		t.Fatalf("issues %d -> %d, want none created", before, after)
	}
}

func TestHandoffRejectsAgentFromOtherWorkspace(t *testing.T) {
	p := newPRHubActionFixture(t)
	other := newPRHubFixture(t, prhub.NewManager(nil, nil, nil))
	foreignAgent := other.agent(t)
	before := p.issueCount(t)

	rec := p.prAction(testHandler.HandOffPullRequest, "acme", "api", "12", "handoff",
		map[string]string{"kind": "fix_checks", "agent_id": foreignAgent})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("handoff: %d, want 404 (%s)", rec.Code, rec.Body.String())
	}
	if after := p.issueCount(t); after != before {
		t.Fatalf("issues %d -> %d, want none created", before, after)
	}
}

func TestHandoffValidatesBody(t *testing.T) {
	p := newPRHubActionFixture(t)
	agentID := p.agent(t)
	for name, body := range map[string]map[string]string{
		"unknown kind":     {"kind": "rewrite_everything", "agent_id": agentID},
		"agent id invalid": {"kind": "fix_checks", "agent_id": "not-a-uuid"},
	} {
		rec := p.prAction(testHandler.HandOffPullRequest, "acme", "api", "12", "handoff", body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400 (%s)", name, rec.Code, rec.Body.String())
		}
	}
}

func TestPRHubHandoffText(t *testing.T) {
	pr := db.PrHubPullRequest{
		RepoOwner: "acme", RepoName: "api", Number: 12,
		Url:     "https://github.com/acme/api/pull/12",
		HeadRef: pgtype.Text{String: "feature/fix-login", Valid: true},
		Reviews: []byte(`[
			{"login":"octocat","state":"CHANGES_REQUESTED","submitted_at":"2026-12-01T10:00:00Z"},
			{"login":"hubot","state":"CHANGES_REQUESTED","submitted_at":"2026-12-01T09:00:00Z"},
			{"login":"hubot","state":"APPROVED","submitted_at":"2026-12-02T09:00:00Z"},
			{"login":"monalisa","state":"APPROVED","submitted_at":"2026-12-01T08:00:00Z"}
		]`),
	}
	const fixInstruction = "Check out this PR with `gh pr checkout 12 -R acme/api` and push your fixes to its existing branch. Do not open a new pull request."
	cases := []struct {
		kind, title  string
		want, absent []string
	}{
		{"fix_checks", "Fix failing checks on acme/api #12",
			[]string{"Checks: failing", fixInstruction}, []string{"octocat", "Review the PR"}},
		{"address_review", "Address review comments on acme/api #12",
			[]string{"@octocat", fixInstruction}, []string{"hubot", "monalisa", "Checks: failing"}},
		{"resolve_conflicts", "Resolve merge conflicts on acme/api #12",
			[]string{fixInstruction}, []string{"Checks: failing", "octocat"}},
		{"first_review", "First-pass review of acme/api #12",
			[]string{"Review the PR and leave comments on GitHub. Do not push commits."}, []string{"gh pr checkout", "Checks: failing"}},
	}
	for _, tc := range cases {
		title, desc := prHubHandoffText(tc.kind, pr)
		if title != tc.title {
			t.Errorf("%s title = %q, want %q", tc.kind, title, tc.title)
		}
		for _, want := range append([]string{pr.Url, "Head branch: feature/fix-login"}, tc.want...) {
			if !strings.Contains(desc, want) {
				t.Errorf("%s description %q lacks %q", tc.kind, desc, want)
			}
		}
		for _, absent := range tc.absent {
			if strings.Contains(desc, absent) {
				t.Errorf("%s description %q contains %q", tc.kind, desc, absent)
			}
		}
	}
}
