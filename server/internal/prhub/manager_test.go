package prhub

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// fakeRepo is one repository served by fakeGitHub.
type fakeRepo struct {
	open    []string // pull request nodes for the batch "open" connection
	recent  []string // nodes for the batch "recent" connection
	history []string // nodes for the paged merged/closed query
	hasMore bool     // the batch shows only the first open node and reports another page
	fail    bool     // the batch alias errors
}

// fakeGitHub serves token mints, installation repositories, batch queries and
// paged single-repo queries.
type fakeGitHub struct {
	t        *testing.T
	mu       sync.Mutex
	repos    map[string]*fakeRepo
	status   int // when set, every GraphQL call answers with this status
	retry    string
	graphql  atomic.Int32 // every /graphql request, whatever the answer
	batches  atomic.Int32
	paged    atomic.Int32
	mintGone bool
	// goneOnPaged makes a paged query answer 401 and every later token mint
	// 404, so the client reports the installation gone mid-sync.
	goneOnPaged bool
	// lowBudget reports 10% of the rate budget left on every API response.
	lowBudget bool
	batchHit  chan struct{}
}

var aliasRe = regexp.MustCompile(`r(\d+): repository\(owner: "([^"]+)", name: "([^"]+)"\)`)

func newFakeGitHub(t *testing.T) (*fakeGitHub, *Client) {
	t.Helper()
	f := &fakeGitHub{t: t, repos: map[string]*fakeRepo{}, batchHit: make(chan struct{}, 64)}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, NewClient("1", testKey(t), srv.URL, srv.Client())
}

func (f *fakeGitHub) set(full string, r *fakeRepo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.repos[full] = r
}

func (f *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lowBudget {
		w.Header().Set("X-RateLimit-Limit", "1000")
		w.Header().Set("X-RateLimit-Remaining", "100")
	}
	switch {
	case strings.HasPrefix(r.URL.Path, "/app/installations/"):
		if f.mintGone {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(tokenJSON("tok")))
	case r.URL.Path == "/installation/repositories":
		names := make([]string, 0, len(f.repos))
		for full := range f.repos {
			names = append(names, fmt.Sprintf(`{"full_name":%q}`, full))
		}
		slices.Sort(names)
		_, _ = w.Write([]byte(`{"repositories":[` + strings.Join(names, ",") + `]}`))
	case r.URL.Path == "/graphql":
		f.graphql.Add(1)
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		if f.status != 0 {
			if f.retry != "" {
				w.Header().Set("Retry-After", f.retry)
			}
			w.WriteHeader(f.status)
			return
		}
		if strings.Contains(body.Query, "r0: repository") {
			f.batches.Add(1)
			_, _ = w.Write([]byte(f.batchResponse(body.Query)))
			select {
			case f.batchHit <- struct{}{}:
			default:
			}
			return
		}
		f.paged.Add(1)
		if f.goneOnPaged {
			f.mintGone = true
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		full := fmt.Sprintf("%v/%v", body.Variables["owner"], body.Variables["name"])
		repo := f.repos[full]
		var nodes []string
		if repo != nil {
			if strings.Contains(body.Query, "states: OPEN") {
				nodes = repo.open
			} else {
				nodes = repo.history
			}
		}
		fmt.Fprintf(w, `{"data":{"repository":{"pullRequests":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[%s]}}}}`,
			strings.Join(nodes, ","))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeGitHub) batchResponse(query string) string {
	var data, errs []string
	for _, m := range aliasRe.FindAllStringSubmatch(query, -1) {
		alias := "r" + m[1]
		repo := f.repos[m[2]+"/"+m[3]]
		if repo == nil || repo.fail {
			data = append(data, fmt.Sprintf("%q:null", alias))
			errs = append(errs, fmt.Sprintf(`{"message":"boom","path":[%q]}`, alias))
			continue
		}
		open := repo.open
		if repo.hasMore {
			open = open[:1] // the batch shows the first page only
		}
		data = append(data, fmt.Sprintf(`%q:{"open":{"pageInfo":{"hasNextPage":%t},"nodes":[%s]},"recent":{"nodes":[%s]}}`,
			alias, repo.hasMore, strings.Join(open, ","), strings.Join(repo.recent, ",")))
	}
	out := `{"data":{` + strings.Join(data, ",") + `}`
	if len(errs) > 0 {
		out += `,"errors":[` + strings.Join(errs, ",") + `]`
	}
	return out + `}`
}

// prNode renders one pull request node. state is OPEN, MERGED or CLOSED.
func prNode(number int, state string, updated time.Time) string {
	merged, closed := "null", "null"
	at := strconv.Quote(updated.UTC().Format(time.RFC3339))
	switch state {
	case "MERGED":
		merged, closed = at, at
	case "CLOSED":
		closed = at
	}
	return fmt.Sprintf(`{"id":"PR_%d","number":%d,"url":"https://github.com/acme/api/pull/%d","title":"pr %d",`+
		`"state":%q,"isDraft":false,"createdAt":%s,"updatedAt":%s,"mergedAt":%s,"closedAt":%s,`+
		`"additions":1,"deletions":1,"changedFiles":1,"author":{"__typename":"User","login":"octocat"},`+
		`"headRefName":"h","headRefOid":"s","baseRefName":"main","reviewDecision":null,`+
		`"reviewRequests":{"nodes":[]},"latestOpinionatedReviews":{"nodes":[]},"reviews":{"nodes":[]},`+
		`"statusCheckRollup":null,"mergeable":"MERGEABLE"}`,
		number, number, number, number, state, at, at, merged, closed)
}

// bindInstallation creates a workspace bound to the installation and returns
// its id. The workspace, binding and hub rows are removed after the test.
func bindInstallation(t *testing.T, pool *pgxpool.Pool, installationID int64) pgtype.UUID {
	t.Helper()
	ctx := context.Background()
	slug := "prhub-test-" + uuid.NewString()[:8]
	var ws pgtype.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO workspace (name, slug) VALUES ($1, $1) RETURNING id`, slug).Scan(&ws); err != nil {
		t.Fatalf("insert workspace: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO github_installation (workspace_id, installation_id, account_login, account_type)
		VALUES ($1, $2, 'acme', 'Organization')`, ws, installationID); err != nil {
		t.Fatalf("insert installation: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM pr_hub_pull_request WHERE workspace_id = $1`, ws)
		_, _ = pool.Exec(ctx, `DELETE FROM pr_hub_sync_state WHERE installation_id = $1`, installationID)
		_, _ = pool.Exec(ctx, `DELETE FROM github_installation WHERE workspace_id = $1`, ws)
		_, _ = pool.Exec(ctx, `DELETE FROM workspace WHERE id = $1`, ws)
	})
	return ws
}

// markStarted lets jobs queue as after Start, without workers to drain them,
// so a test can inspect the queue.
func markStarted(m *Manager) *Manager {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.started = true
	return m
}

// changeRecorder collects onChanged calls.
type changeRecorder struct {
	mu    sync.Mutex
	calls []pgtype.UUID
	hit   chan pgtype.UUID
}

func newChangeRecorder() *changeRecorder { return &changeRecorder{hit: make(chan pgtype.UUID, 64)} }

func (c *changeRecorder) fn(_ context.Context, ws pgtype.UUID) {
	c.mu.Lock()
	c.calls = append(c.calls, ws)
	c.mu.Unlock()
	c.hit <- ws
}

func (c *changeRecorder) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.calls)
}

func seedOpen(t *testing.T, q *db.Queries, ws pgtype.UUID, inst int64, repo string, number int32) {
	t.Helper()
	owner, name, _ := strings.Cut(repo, "/")
	now := time.Now()
	if _, err := q.UpsertPRHubPullRequest(context.Background(), db.UpsertPRHubPullRequestParams{
		WorkspaceID: ws, InstallationID: inst, RepoOwner: owner, RepoName: name, Number: number,
		NodeID: "seed", Title: "seed", Url: "https://github.com/" + repo + "/pull/" + strconv.Itoa(int(number)),
		State: "open", ReviewRequests: []byte("[]"), Reviews: []byte("[]"), GhCreatedAt: ts(now), GhUpdatedAt: ts(now),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

func getRow(t *testing.T, q *db.Queries, ws pgtype.UUID, repo string, number int32) (db.PrHubPullRequest, bool) {
	t.Helper()
	owner, name, _ := strings.Cut(repo, "/")
	row, err := q.GetPRHubPullRequest(context.Background(), db.GetPRHubPullRequestParams{
		WorkspaceID: ws, RepoOwner: owner, RepoName: name, Number: number,
	})
	if err != nil {
		return row, false
	}
	return row, true
}

var (
	acmeAPI = RepoRef{Owner: "acme", Name: "api"}
	acmeWeb = RepoRef{Owner: "acme", Name: "web"}
)

func TestSyncFansOutToBoundWorkspaces(t *testing.T) {
	q, pool := newTestQueries(t)
	inst := randomInstallationID()
	ws1 := bindInstallation(t, pool, inst)
	ws2 := bindInstallation(t, pool, inst)
	fake, client := newFakeGitHub(t)
	now := time.Now()
	fake.set("acme/api", &fakeRepo{open: []string{prNode(1, "OPEN", now)}, recent: []string{prNode(2, "MERGED", now)}})

	rec := newChangeRecorder()
	m := NewManager(client, q, rec.fn)
	res := m.SyncRepos(context.Background(), inst, []RepoRef{acmeAPI})
	if err := res[acmeAPI]; err != nil {
		t.Fatalf("sync error: %v", err)
	}
	for _, ws := range []pgtype.UUID{ws1, ws2} {
		open, ok := getRow(t, q, ws, "acme/api", 1)
		if !ok || open.State != "open" {
			t.Fatalf("workspace %v: open row = %+v, found %v", ws, open, ok)
		}
		if string(open.ReviewRequests) != "[]" || string(open.Reviews) != "[]" {
			t.Fatalf("json columns = %s / %s, want []", open.ReviewRequests, open.Reviews)
		}
		merged, ok := getRow(t, q, ws, "acme/api", 2)
		if !ok || merged.State != "merged" || !merged.MergedAt.Valid {
			t.Fatalf("workspace %v: merged row = %+v, found %v", ws, merged, ok)
		}
		if open.MergedAt.Valid || open.ClosedAt.Valid || open.FirstReviewAt.Valid {
			t.Fatalf("open row has unexpected times: %+v", open)
		}
	}
	if rec.count() != 2 {
		t.Fatalf("onChanged calls = %d, want 2", rec.count())
	}
	if !slices.Contains(rec.calls, ws1) || !slices.Contains(rec.calls, ws2) {
		t.Fatalf("onChanged workspaces = %v", rec.calls)
	}
}

func TestSyncBatchPartialFailureKeepsOthers(t *testing.T) {
	q, pool := newTestQueries(t)
	inst := randomInstallationID()
	ws := bindInstallation(t, pool, inst)
	seedOpen(t, q, ws, inst, "acme/web", 5)
	fake, client := newFakeGitHub(t)
	fake.set("acme/api", &fakeRepo{open: []string{prNode(1, "OPEN", time.Now())}})
	fake.set("acme/web", &fakeRepo{fail: true})

	m := NewManager(client, q, nil)
	res := m.SyncRepos(context.Background(), inst, []RepoRef{acmeAPI, acmeWeb})
	if res[acmeAPI] != nil || res[acmeWeb] == nil {
		t.Fatalf("results = %v", res)
	}
	if _, ok := getRow(t, q, ws, "acme/api", 1); !ok {
		t.Fatal("acme/api row was not written")
	}
	row, ok := getRow(t, q, ws, "acme/web", 5)
	if !ok || row.State != "open" || row.Title != "seed" {
		t.Fatalf("acme/web row changed: %+v", row)
	}
	if got := m.StaleRepos(ws); !slices.Equal(got, []string{"acme/web"}) {
		t.Fatalf("StaleRepos = %v, want [acme/web]", got)
	}

	// A clean sync clears the stale mark.
	fake.set("acme/web", &fakeRepo{open: []string{prNode(5, "OPEN", time.Now())}})
	m.SyncRepos(context.Background(), inst, []RepoRef{acmeWeb})
	if got := m.StaleRepos(ws); len(got) != 0 {
		t.Fatalf("StaleRepos after clean sync = %v", got)
	}
}

func TestSyncMarksMissingOpenAsClosed(t *testing.T) {
	q, pool := newTestQueries(t)
	inst := randomInstallationID()
	ws := bindInstallation(t, pool, inst)
	seedOpen(t, q, ws, inst, "acme/api", 9)
	fake, client := newFakeGitHub(t)
	fake.set("acme/api", &fakeRepo{open: []string{prNode(1, "OPEN", time.Now())}})

	rec := newChangeRecorder()
	m := NewManager(client, q, rec.fn)
	m.SyncRepos(context.Background(), inst, []RepoRef{acmeAPI})
	row, ok := getRow(t, q, ws, "acme/api", 9)
	if !ok || row.State != "closed" || !row.ClosedAt.Valid {
		t.Fatalf("missing open row = %+v, want closed", row)
	}
	if rec.count() != 1 {
		t.Fatalf("onChanged calls = %d, want 1", rec.count())
	}
}

func TestSyncWithoutChangesDoesNotNotify(t *testing.T) {
	q, pool := newTestQueries(t)
	inst := randomInstallationID()
	bindInstallation(t, pool, inst)
	fake, client := newFakeGitHub(t)
	fake.set("acme/api", &fakeRepo{})

	rec := newChangeRecorder()
	m := NewManager(client, q, rec.fn)
	if err := m.SyncRepos(context.Background(), inst, []RepoRef{acmeAPI})[acmeAPI]; err != nil {
		t.Fatalf("sync: %v", err)
	}
	if rec.count() != 0 {
		t.Fatalf("onChanged calls = %d, want 0", rec.count())
	}
}

func TestSyncPagesOpenWhenMoreThanFirstPage(t *testing.T) {
	q, pool := newTestQueries(t)
	inst := randomInstallationID()
	ws := bindInstallation(t, pool, inst)
	seedOpen(t, q, ws, inst, "acme/api", 30)
	fake, client := newFakeGitHub(t)
	now := time.Now()
	// The batch page shows only #1; the full listing also has #30, which must
	// therefore not be marked gone.
	fake.set("acme/api", &fakeRepo{
		open:    []string{prNode(1, "OPEN", now), prNode(30, "OPEN", now)},
		hasMore: true,
	})

	m := NewManager(client, q, nil)
	if err := m.SyncRepos(context.Background(), inst, []RepoRef{acmeAPI})[acmeAPI]; err != nil {
		t.Fatalf("sync: %v", err)
	}
	if fake.paged.Load() != 1 {
		t.Fatalf("paged calls = %d, want 1", fake.paged.Load())
	}
	if row, _ := getRow(t, q, ws, "acme/api", 30); row.State != "open" || row.Title != "pr 30" {
		t.Fatalf("row 30 = %+v, want open from the full listing", row)
	}
}

func TestSyncInstallationGoneTouchesNothing(t *testing.T) {
	q, pool := newTestQueries(t)
	inst := randomInstallationID()
	ws := bindInstallation(t, pool, inst)
	seedOpen(t, q, ws, inst, "acme/api", 3)
	fake, client := newFakeGitHub(t)
	fake.mintGone = true

	rec := newChangeRecorder()
	m := NewManager(client, q, rec.fn)
	res := m.SyncRepos(context.Background(), inst, []RepoRef{acmeAPI})
	if len(res) != 0 {
		t.Fatalf("results = %v, want none", res)
	}
	if row, _ := getRow(t, q, ws, "acme/api", 3); row.State != "open" {
		t.Fatalf("row changed: %+v", row)
	}
	if rec.count() != 0 || len(m.StaleRepos(ws)) != 0 {
		t.Fatalf("onChanged=%d stale=%v", rec.count(), m.StaleRepos(ws))
	}
}

func TestSyncRateLimitPausesInstallation(t *testing.T) {
	q, pool := newTestQueries(t)
	inst := randomInstallationID()
	bindInstallation(t, pool, inst)
	fake, client := newFakeGitHub(t)
	fake.status = http.StatusTooManyRequests
	fake.retry = "120"

	m := NewManager(client, q, nil)
	base := time.Now()
	m.now = func() time.Time { return base }
	repos := make([]RepoRef, 12)
	for i := range repos {
		repos[i] = RepoRef{Owner: "acme", Name: fmt.Sprintf("repo%d", i)}
	}
	res := m.SyncRepos(context.Background(), inst, repos)
	for _, r := range repos {
		if _, ok := res[r].(*RateLimitError); !ok {
			t.Fatalf("%s: err = %v, want *RateLimitError", r, res[r])
		}
	}
	if got := m.pauseFor(inst); got != 120*time.Second {
		t.Fatalf("pause = %v, want 120s", got)
	}
	// Twelve repos make two batches; the second is not sent once the first is
	// rate limited.
	if n := fake.graphql.Load(); n != 1 {
		t.Fatalf("GraphQL requests = %d, want 1", n)
	}
	// Nothing is sent while the installation is paused.
	fake.status = 0
	m.SyncRepos(context.Background(), inst, repos[:1])
	if n := fake.graphql.Load(); n != 1 {
		t.Fatalf("GraphQL requests while paused = %d, want 1", n)
	}
}

func TestNotifyDebouncesPerRepo(t *testing.T) {
	q, pool := newTestQueries(t)
	inst := randomInstallationID()
	ws := bindInstallation(t, pool, inst)
	fake, client := newFakeGitHub(t)
	fake.set("acme/api", &fakeRepo{open: []string{prNode(1, "OPEN", time.Now())}})

	rec := newChangeRecorder()
	m := NewManager(client, q, rec.fn)
	m.debounce = 50 * time.Millisecond
	m.sweepInterval = 0 // no sweep, backfill or prune loop in this test
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx)

	body := []byte(fmt.Sprintf(`{"action":"synchronize","installation":{"id":%d},"repository":{"name":"api","owner":{"login":"acme"}}}`, inst))
	for i := 0; i < 3; i++ {
		m.Notify(ctx, "pull_request", body)
	}
	m.Notify(ctx, "pull_request", []byte(`{not json`))
	m.Notify(ctx, "pull_request", []byte(`{"installation":{"id":1}}`))

	select {
	case got := <-rec.hit:
		if got != ws {
			t.Fatalf("onChanged workspace = %v, want %v", got, ws)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no sync after debounce")
	}
	// Give a second (wrong) sync time to show up.
	time.Sleep(4 * m.debounce)
	if n := fake.batches.Load(); n != 1 {
		t.Fatalf("batch queries = %d, want 1", n)
	}
}

func TestBackfillRecordsState(t *testing.T) {
	q, pool := newTestQueries(t)
	inst := randomInstallationID()
	ws := bindInstallation(t, pool, inst)
	fake, client := newFakeGitHub(t)
	now := time.Now()
	fake.set("acme/api", &fakeRepo{
		open:    []string{prNode(1, "OPEN", now)},
		history: []string{prNode(2, "MERGED", now.Add(-24*time.Hour)), prNode(3, "MERGED", now.Add(-100*24*time.Hour))},
	})

	rec := newChangeRecorder()
	m := NewManager(client, q, rec.fn)
	if err := m.Backfill(context.Background(), inst); err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	st, err := q.GetPRHubSyncState(context.Background(), inst)
	if err != nil || !st.BackfilledAt.Valid || !st.LastFullSyncAt.Valid {
		t.Fatalf("sync state = %+v, err %v", st, err)
	}
	if row, ok := getRow(t, q, ws, "acme/api", 2); !ok || row.State != "merged" {
		t.Fatalf("history row = %+v, found %v", row, ok)
	}
	if _, ok := getRow(t, q, ws, "acme/api", 3); ok {
		t.Fatal("history older than the retention window was stored")
	}
	if _, ok := getRow(t, q, ws, "acme/api", 1); !ok {
		t.Fatal("open row missing after backfill")
	}
	if rec.count() != 1 {
		t.Fatalf("onChanged calls = %d, want 1", rec.count())
	}
}

func TestPruneDeletesOldHistory(t *testing.T) {
	q, pool := newTestQueries(t)
	ctx := context.Background()
	ws := pgUUID(uuid.New())
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, "DELETE FROM pr_hub_pull_request WHERE workspace_id = $1", ws)
	})
	now := time.Now()
	for number, age := range map[int32]int{1: 91, 2: 89} {
		at := ts(now.Add(-time.Duration(age) * 24 * time.Hour))
		if _, err := q.UpsertPRHubPullRequest(ctx, db.UpsertPRHubPullRequestParams{
			WorkspaceID: ws, InstallationID: 1, RepoOwner: "acme", RepoName: "api", Number: number,
			NodeID: "n", Title: "t", Url: "u", State: "merged", ReviewRequests: []byte("[]"), Reviews: []byte("[]"),
			GhCreatedAt: at, GhUpdatedAt: at, MergedAt: at, ClosedAt: at,
		}); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	_, client := newFakeGitHub(t)
	m := NewManager(client, q, nil)
	n, err := m.Prune(ctx, now)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if n < 1 {
		t.Fatalf("pruned %d rows, want at least 1", n)
	}
	if _, ok := getRow(t, q, ws, "acme/api", 1); ok {
		t.Fatal("91-day-old row survived")
	}
	if _, ok := getRow(t, q, ws, "acme/api", 2); !ok {
		t.Fatal("89-day-old row was deleted")
	}
}

func TestRequestSweepIfStale(t *testing.T) {
	q, pool := newTestQueries(t)
	inst := randomInstallationID()
	ws := bindInstallation(t, pool, inst)
	_, client := newFakeGitHub(t)
	m := markStarted(NewManager(client, q, nil))
	ctx := context.Background()

	// No rows yet: stale, so a sweep is queued (no workers drain it, so it
	// stays queued).
	if !m.RequestSweepIfStale(ctx, ws) {
		t.Fatal("expected a queued sweep for a workspace with no rows")
	}

	// Fresh rows: nothing new is queued.
	other := bindInstallation(t, pool, randomInstallationID())
	seedOpen(t, q, other, inst, "acme/api", 1)
	if m.RequestSweepIfStale(ctx, other) {
		t.Fatal("fresh workspace reported a pending sync")
	}
}

func TestNilAndDisabledManagerAreNoops(t *testing.T) {
	ctx := context.Background()
	ws := pgUUID(uuid.New())
	for name, m := range map[string]*Manager{"nil": nil, "disabled": NewManager(nil, nil, nil)} {
		t.Run(name, func(t *testing.T) {
			if m.Enabled() {
				t.Fatal("Enabled() = true")
			}
			m.Start(ctx)
			m.Notify(ctx, "pull_request", []byte(`{"installation":{"id":1},"repository":{"name":"api","owner":{"login":"acme"}}}`))
			if m.RequestSweepIfStale(ctx, ws) {
				t.Fatal("RequestSweepIfStale = true")
			}
			if got := m.SyncRepos(ctx, 1, []RepoRef{acmeAPI}); got != nil {
				t.Fatalf("SyncRepos = %v", got)
			}
			if err := m.Backfill(ctx, 1); err != nil {
				t.Fatalf("Backfill = %v", err)
			}
			if n, err := m.Prune(ctx, time.Now()); n != 0 || err != nil {
				t.Fatalf("Prune = %d, %v", n, err)
			}
			if got := m.StaleRepos(ws); got != nil {
				t.Fatalf("StaleRepos = %v", got)
			}
		})
	}
}

func TestSyncIdenticalDataNotifiesOnce(t *testing.T) {
	q, pool := newTestQueries(t)
	inst := randomInstallationID()
	bindInstallation(t, pool, inst)
	fake, client := newFakeGitHub(t)
	updated := time.Now().Add(-time.Hour)
	fake.set("acme/api", &fakeRepo{open: []string{prNode(1, "OPEN", updated)}})

	rec := newChangeRecorder()
	m := NewManager(client, q, rec.fn)
	ctx := context.Background()
	m.SyncRepos(ctx, inst, []RepoRef{acmeAPI})
	m.SyncRepos(ctx, inst, []RepoRef{acmeAPI})
	if rec.count() != 1 {
		t.Fatalf("onChanged calls after two identical syncs = %d, want 1", rec.count())
	}
	fake.set("acme/api", &fakeRepo{open: []string{prNode(1, "OPEN", updated.Add(time.Minute))}})
	m.SyncRepos(ctx, inst, []RepoRef{acmeAPI})
	if rec.count() != 2 {
		t.Fatalf("onChanged calls after a content change = %d, want 2", rec.count())
	}
}

func TestSyncGoneWhilePagingTouchesNothing(t *testing.T) {
	q, pool := newTestQueries(t)
	inst := randomInstallationID()
	ws := bindInstallation(t, pool, inst)
	seedOpen(t, q, ws, inst, "acme/web", 9)
	fake, client := newFakeGitHub(t)
	now := time.Now()
	fake.set("acme/api", &fakeRepo{open: []string{prNode(1, "OPEN", now), prNode(2, "OPEN", now)}, hasMore: true})
	fake.set("acme/web", &fakeRepo{})
	fake.goneOnPaged = true

	rec := newChangeRecorder()
	m := NewManager(client, q, rec.fn)
	res := m.SyncRepos(context.Background(), inst, []RepoRef{acmeAPI, acmeWeb})
	if len(res) != 0 {
		t.Fatalf("results = %v, want none", res)
	}
	if _, ok := getRow(t, q, ws, "acme/api", 1); ok {
		t.Fatal("first-page row was written for a gone installation")
	}
	if row, _ := getRow(t, q, ws, "acme/web", 9); row.State != "open" {
		t.Fatalf("acme/web row changed: %+v", row)
	}
	if rec.count() != 0 || len(m.StaleRepos(ws)) != 0 {
		t.Fatalf("onChanged=%d stale=%v", rec.count(), m.StaleRepos(ws))
	}
}

func TestBackfillPartialFailureRecordsAndSweepsNext(t *testing.T) {
	q, pool := newTestQueries(t)
	inst := randomInstallationID()
	ws := bindInstallation(t, pool, inst)
	fake, client := newFakeGitHub(t)
	now := time.Now()
	fake.set("acme/api", &fakeRepo{history: []string{prNode(2, "MERGED", now.Add(-time.Hour))}})
	fake.set("acme/web", &fakeRepo{fail: true})

	m := NewManager(client, q, nil)
	ctx := context.Background()
	if err := m.Backfill(ctx, inst); err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	st, err := q.GetPRHubSyncState(ctx, inst)
	if err != nil || !st.BackfilledAt.Valid {
		t.Fatalf("backfilled_at not recorded: %+v, %v", st, err)
	}
	if _, ok := getRow(t, q, ws, "acme/api", 2); !ok {
		t.Fatal("history of the reachable repo is missing")
	}
	if got := m.StaleRepos(ws); !slices.Equal(got, []string{"acme/web"}) {
		t.Fatalf("StaleRepos = %v, want [acme/web]", got)
	}

	// The next tick sweeps the installation instead of backfilling it again.
	markStarted(m)
	m.sweepAll(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.queued[job{kind: jobSweep, installationID: inst}] {
		t.Fatal("sweep not queued")
	}
	if m.queued[job{kind: jobBackfill, installationID: inst}] {
		t.Fatal("backfill queued again")
	}
}

func TestBackfillRateLimitedIsNotRecorded(t *testing.T) {
	q, pool := newTestQueries(t)
	inst := randomInstallationID()
	bindInstallation(t, pool, inst)
	fake, client := newFakeGitHub(t)
	fake.set("acme/api", &fakeRepo{})
	fake.status = http.StatusTooManyRequests
	fake.retry = "60"

	m := NewManager(client, q, nil)
	if err := m.Backfill(context.Background(), inst); err == nil {
		t.Fatal("Backfill succeeded under a rate limit")
	}
	if st, err := q.GetPRHubSyncState(context.Background(), inst); err == nil && st.BackfilledAt.Valid {
		t.Fatal("backfilled_at recorded although the history pass did not run")
	}
}

func TestBackfillJobWaitsForRateBudget(t *testing.T) {
	q, pool := newTestQueries(t)
	ctx := context.Background()
	for name, setup := range map[string]func(*Manager, *fakeGitHub, int64){
		"paused": func(m *Manager, _ *fakeGitHub, inst int64) { m.pause(inst, time.Minute) },
		"low budget": func(m *Manager, f *fakeGitHub, inst int64) {
			f.lowBudget = true
			if _, err := m.client.GraphQL(ctx, inst, "query { viewer { login } }", nil); err != nil {
				t.Fatalf("prime budget: %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			inst := randomInstallationID()
			bindInstallation(t, pool, inst)
			fake, client := newFakeGitHub(t)
			fake.set("acme/api", &fakeRepo{open: []string{prNode(1, "OPEN", time.Now())}})
			m := NewManager(client, q, nil)
			setup(m, fake, inst)
			before := fake.graphql.Load()

			m.run(ctx, job{kind: jobBackfill, installationID: inst})
			if n := fake.graphql.Load() - before; n != 0 {
				t.Fatalf("GraphQL requests = %d, want 0", n)
			}
			if st, err := q.GetPRHubSyncState(ctx, inst); err == nil && st.BackfilledAt.Valid {
				t.Fatal("backfill ran")
			}
		})
	}
}

func TestNotifyInstallationBackfillsOnlyWhenUnset(t *testing.T) {
	q, pool := newTestQueries(t)
	ctx := context.Background()
	_, client := newFakeGitHub(t)
	m := markStarted(NewManager(client, q, nil))
	body := func(inst int64) []byte {
		return []byte(fmt.Sprintf(`{"action":"unsuspend","installation":{"id":%d}}`, inst))
	}

	fresh := randomInstallationID()
	bindInstallation(t, pool, fresh)
	m.Notify(ctx, "installation", body(fresh))

	done := randomInstallationID()
	bindInstallation(t, pool, done)
	if err := q.UpsertPRHubSyncState(ctx, db.UpsertPRHubSyncStateParams{
		InstallationID: done, BackfilledAt: ts(time.Now()),
	}); err != nil {
		t.Fatal(err)
	}
	m.Notify(ctx, "installation", body(done))

	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.queued[job{kind: jobBackfill, installationID: fresh}] {
		t.Fatal("unbackfilled installation was not queued")
	}
	if m.queued[job{kind: jobBackfill, installationID: done}] {
		t.Fatal("backfilled installation was queued again")
	}
}

func TestSyncRepoInFlightIsSkippedAndRetried(t *testing.T) {
	q, pool := newTestQueries(t)
	inst := randomInstallationID()
	bindInstallation(t, pool, inst)
	fake, client := newFakeGitHub(t)
	fake.set("acme/api", &fakeRepo{})
	fake.set("acme/web", &fakeRepo{})

	m := markStarted(NewManager(client, q, nil))
	k := repoKey{installationID: inst, repo: acmeAPI}
	m.syncing[k] = true
	res := m.SyncRepos(context.Background(), inst, []RepoRef{acmeAPI, acmeWeb})
	if _, ok := res[acmeAPI]; ok {
		t.Fatalf("in-flight repo synced again: %v", res)
	}
	if _, ok := res[acmeWeb]; !ok {
		t.Fatalf("other repo missing from result: %v", res)
	}
	m.mu.Lock()
	again := m.again[k]
	m.mu.Unlock()
	if !again {
		t.Fatal("in-flight repo not flagged to sync again")
	}

	m.release(inst, []RepoRef{acmeAPI})
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.syncing[k] || m.again[k] {
		t.Fatalf("claim not released: syncing=%v again=%v", m.syncing[k], m.again[k])
	}
	if !m.queued[job{kind: jobRepo, installationID: inst, repo: acmeAPI}] {
		t.Fatal("follow-up repo sync not queued")
	}
}

func TestRequestSweepIfStaleHonoursRecentFullSync(t *testing.T) {
	q, pool := newTestQueries(t)
	inst := randomInstallationID()
	ws := bindInstallation(t, pool, inst)
	ctx := context.Background()
	// The installation has no pull requests, so the workspace has no rows,
	// but it was fully synced moments ago.
	if err := q.UpsertPRHubSyncState(ctx, db.UpsertPRHubSyncStateParams{
		InstallationID: inst, LastFullSyncAt: ts(time.Now()),
	}); err != nil {
		t.Fatal(err)
	}
	_, client := newFakeGitHub(t)
	m := markStarted(NewManager(client, q, nil))
	if m.RequestSweepIfStale(ctx, ws) {
		t.Fatal("sweep requested right after a full sync")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.queued[job{kind: jobSweep, installationID: inst}] {
		t.Fatal("sweep queued")
	}
}

func TestRequestSweepIgnoresFreshness(t *testing.T) {
	q, pool := newTestQueries(t)
	inst := randomInstallationID()
	ws := bindInstallation(t, pool, inst)
	ctx := context.Background()
	seedOpen(t, q, ws, inst, "acme/api", 1)
	if err := q.UpsertPRHubSyncState(ctx, db.UpsertPRHubSyncStateParams{
		InstallationID: inst, LastFullSyncAt: ts(time.Now()),
	}); err != nil {
		t.Fatal(err)
	}
	_, client := newFakeGitHub(t)
	m := markStarted(NewManager(client, q, nil))
	if m.RequestSweepIfStale(ctx, ws) {
		t.Fatal("fresh workspace reported a pending sync")
	}
	if !m.RequestSweep(ctx, ws) {
		t.Fatal("RequestSweep did not report a pending sweep")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.queued[job{kind: jobSweep, installationID: inst}] {
		t.Fatal("sweep not queued")
	}
}

func TestManagerNotStartedQueuesNothing(t *testing.T) {
	q, pool := newTestQueries(t)
	inst := randomInstallationID()
	ws := bindInstallation(t, pool, inst)
	_, client := newFakeGitHub(t)
	m := NewManager(client, q, nil)
	ctx := context.Background()

	// Without workers a queued sweep would never run and the page would show
	// a sync pending forever.
	if m.RequestSweepIfStale(ctx, ws) {
		t.Fatal("RequestSweepIfStale reported pending before Start")
	}
	if m.RequestSweep(ctx, ws) {
		t.Fatal("RequestSweep reported pending before Start")
	}
	m.Notify(ctx, "installation", []byte(fmt.Sprintf(`{"action":"created","installation":{"id":%d}}`, inst)))
	m.mu.Lock()
	queued := len(m.queued)
	m.mu.Unlock()
	if queued != 0 || len(m.queue) != 0 {
		t.Fatalf("jobs queued before Start: %d (channel %d)", queued, len(m.queue))
	}

	markStarted(m)
	if !m.RequestSweepIfStale(ctx, ws) {
		t.Fatal("RequestSweepIfStale did not queue a sweep once started")
	}
}

func TestBackfillEveryRepoFailingIsNotRecorded(t *testing.T) {
	q, pool := newTestQueries(t)
	inst := randomInstallationID()
	bindInstallation(t, pool, inst)
	fake, client := newFakeGitHub(t)
	fake.set("acme/api", &fakeRepo{fail: true})
	fake.set("acme/web", &fakeRepo{fail: true})

	m := markStarted(NewManager(client, q, nil))
	ctx := context.Background()
	if err := m.Backfill(ctx, inst); err == nil {
		t.Fatal("Backfill succeeded although every repo failed")
	}
	if st, err := q.GetPRHubSyncState(ctx, inst); err == nil && st.BackfilledAt.Valid {
		t.Fatal("backfilled_at recorded although no history pass succeeded")
	}
	// The next tick backfills the installation again.
	m.sweepAll(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.queued[job{kind: jobBackfill, installationID: inst}] {
		t.Fatal("backfill not queued again")
	}
}

func TestSweepClosesRowsOfReposNoLongerListed(t *testing.T) {
	q, pool := newTestQueries(t)
	inst := randomInstallationID()
	ws := bindInstallation(t, pool, inst)
	seedOpen(t, q, ws, inst, "Acme/Api", 1)
	seedOpen(t, q, ws, inst, "acme/gone", 2)
	// The same repo synced through another installation is not this sweep's.
	seedOpen(t, q, ws, randomInstallationID(), "acme/other", 3)
	fake, client := newFakeGitHub(t)
	// Rows keep GitHub's case; the listed set is compared case-insensitively.
	fake.set("Acme/Api", &fakeRepo{open: []string{prNode(1, "OPEN", time.Now())}})

	rec := newChangeRecorder()
	m := NewManager(client, q, rec.fn)
	m.SetStaleForTesting(ws, []RepoRef{{Owner: "acme", Name: "gone"}, {Owner: "Acme", Name: "Api"}})
	m.sweepInstallation(context.Background(), inst)

	if row, _ := getRow(t, q, ws, "acme/gone", 2); row.State != "closed" || !row.ClosedAt.Valid {
		t.Fatalf("unlisted repo row = %+v, want closed", row)
	}
	if row, _ := getRow(t, q, ws, "Acme/Api", 1); row.State != "open" {
		t.Fatalf("listed repo row = %+v, want open", row)
	}
	if row, _ := getRow(t, q, ws, "acme/other", 3); row.State != "open" {
		t.Fatalf("other installation's row = %+v, want open", row)
	}
	if got := m.StaleRepos(ws); len(got) != 0 {
		t.Fatalf("StaleRepos = %v, want the unlisted repo's mark dropped and the listed one cleared by its sync", got)
	}
	if rec.count() == 0 {
		t.Fatal("onChanged not called for the closed rows")
	}
}

func TestNotifyInstallationDeletedClosesRows(t *testing.T) {
	q, pool := newTestQueries(t)
	inst := randomInstallationID()
	ws := bindInstallation(t, pool, inst)
	seedOpen(t, q, ws, inst, "acme/api", 1)
	other := randomInstallationID()
	seedOpen(t, q, ws, other, "acme/web", 2)
	_, client := newFakeGitHub(t)

	rec := newChangeRecorder()
	m := NewManager(client, q, rec.fn)
	m.SetStaleForTesting(ws, []RepoRef{acmeAPI, acmeWeb})
	m.Notify(context.Background(), "installation", []byte(fmt.Sprintf(`{"action":"deleted","installation":{"id":%d}}`, inst)))

	if row, _ := getRow(t, q, ws, "acme/api", 1); row.State != "closed" || !row.ClosedAt.Valid {
		t.Fatalf("removed installation's row = %+v, want closed", row)
	}
	if row, _ := getRow(t, q, ws, "acme/web", 2); row.State != "open" {
		t.Fatalf("other installation's row = %+v, want open", row)
	}
	if got := m.StaleRepos(ws); !slices.Equal(got, []string{"acme/web"}) {
		t.Fatalf("StaleRepos = %v, want [acme/web]", got)
	}
	if rec.count() != 1 {
		t.Fatalf("onChanged calls = %d, want 1", rec.count())
	}
}
