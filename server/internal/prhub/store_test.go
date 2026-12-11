package prhub

import (
	"context"
	"math/rand/v2"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func newTestQueries(t *testing.T) (*db.Queries, *pgxpool.Pool) {
	t.Helper()
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("DATABASE_URL not set")
	}
	pool, err := pgxpool.New(context.Background(), dbURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(context.Background()); err != nil {
		t.Fatalf("ping: %v", err)
	}
	return db.New(pool), pool
}

func pgUUID(id uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: id, Valid: true} }

func ts(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }

func TestStoreUpsertAndListOpenExcludesHidden(t *testing.T) {
	q, pool := newTestQueries(t)
	ctx := context.Background()
	inst := randomInstallationID()
	ws := bindInstallation(t, pool, inst)
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, "DELETE FROM pr_hub_hidden_repo WHERE workspace_id = $1", ws)
	})

	now := time.Now()
	pr := func(owner, name string, number int32, title string) db.UpsertPRHubPullRequestParams {
		return db.UpsertPRHubPullRequestParams{
			WorkspaceID:    ws,
			InstallationID: inst,
			RepoOwner:      owner,
			RepoName:       name,
			Number:         number,
			NodeID:         "node",
			Title:          title,
			Url:            "https://github.com/" + owner + "/" + name + "/pull/1",
			State:          "open",
			AuthorLogin:    pgtype.Text{String: "octocat", Valid: true},
			ReviewRequests: []byte("[]"),
			Reviews:        []byte("[]"),
			GhCreatedAt:    ts(now),
			GhUpdatedAt:    ts(now),
		}
	}
	first := pr("acme", "api", 1, "first")
	// A row synced through an installation no longer bound to the workspace
	// is left out of the list.
	unbound := pr("acme", "api", 3, "unbound")
	unbound.InstallationID = randomInstallationID()
	for _, p := range []db.UpsertPRHubPullRequestParams{first, pr("acme", "api", 2, "second"), pr("acme", "web", 1, "web"), unbound} {
		if _, err := q.UpsertPRHubPullRequest(ctx, p); err != nil {
			t.Fatalf("upsert: %v", err)
		}
	}
	if err := q.InsertPRHubHiddenRepo(ctx, db.InsertPRHubHiddenRepoParams{
		WorkspaceID: ws, RepoOwner: "acme", RepoName: "web", HiddenBy: pgUUID(uuid.New()),
	}); err != nil {
		t.Fatalf("hide: %v", err)
	}

	rows, err := q.ListPRHubOpenPullRequests(ctx, ws)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("want 2 open rows, got %d", len(rows))
	}

	first.Title = "first renamed"
	if _, err := q.UpsertPRHubPullRequest(ctx, first); err != nil {
		t.Fatalf("re-upsert: %v", err)
	}
	rows, err = q.ListPRHubOpenPullRequests(ctx, ws)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("want 2 rows after re-upsert, got %d", len(rows))
	}
	renamed := false
	for _, r := range rows {
		if r.Number == 1 && r.Title == "first renamed" {
			renamed = true
		}
	}
	if !renamed {
		t.Fatal("title was not updated")
	}

	if err := q.MarkPRHubPullRequestsGone(ctx, db.MarkPRHubPullRequestsGoneParams{
		WorkspaceID: ws, RepoOwner: "acme", RepoName: "api", Numbers: []int32{first.Number},
	}); err != nil {
		t.Fatalf("mark gone: %v", err)
	}
	rows, err = q.ListPRHubOpenPullRequests(ctx, ws)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("want 1 row after mark gone, got %d", len(rows))
	}
}

func TestStoreMarkGoneLeavesMergedRows(t *testing.T) {
	q, pool := newTestQueries(t)
	ctx := context.Background()
	ws := pgUUID(uuid.New())
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, "DELETE FROM pr_hub_pull_request WHERE workspace_id = $1", ws)
	})

	merged := time.Now().Add(-time.Hour).Truncate(time.Microsecond)
	if _, err := q.UpsertPRHubPullRequest(ctx, db.UpsertPRHubPullRequestParams{
		WorkspaceID: ws, InstallationID: 1, RepoOwner: "acme", RepoName: "api", Number: 7,
		NodeID: "node", Title: "merged", Url: "https://github.com/acme/api/pull/7", State: "merged",
		ReviewRequests: []byte("[]"), Reviews: []byte("[]"), MergedAt: ts(merged),
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := q.MarkPRHubPullRequestsGone(ctx, db.MarkPRHubPullRequestsGoneParams{
		WorkspaceID: ws, RepoOwner: "acme", RepoName: "api", Numbers: []int32{7},
	}); err != nil {
		t.Fatalf("mark gone: %v", err)
	}
	row, err := q.GetPRHubPullRequest(ctx, db.GetPRHubPullRequestParams{
		WorkspaceID: ws, RepoOwner: "acme", RepoName: "api", Number: 7,
	})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if row.State != "merged" || row.ClosedAt.Valid {
		t.Fatalf("merged row changed: state=%q closed_at=%v", row.State, row.ClosedAt)
	}
}

func TestStoreUpsertSyncStateKeepsUnsetColumns(t *testing.T) {
	q, pool := newTestQueries(t)
	ctx := context.Background()
	inst := randomInstallationID()
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, "DELETE FROM pr_hub_sync_state WHERE installation_id = $1", inst)
	})

	backfilled := time.Now().Add(-time.Hour).Truncate(time.Microsecond)
	if err := q.UpsertPRHubSyncState(ctx, db.UpsertPRHubSyncStateParams{
		InstallationID: inst, BackfilledAt: ts(backfilled), LastFullSyncAt: ts(backfilled),
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	full := time.Now().Truncate(time.Microsecond)
	if err := q.UpsertPRHubSyncState(ctx, db.UpsertPRHubSyncStateParams{
		InstallationID: inst, LastFullSyncAt: ts(full),
	}); err != nil {
		t.Fatalf("upsert full sync: %v", err)
	}
	st, err := q.GetPRHubSyncState(ctx, inst)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !st.BackfilledAt.Valid || !st.BackfilledAt.Time.Equal(backfilled) {
		t.Fatalf("backfilled_at = %v, want %v", st.BackfilledAt, backfilled)
	}
	if !st.LastFullSyncAt.Time.Equal(full) {
		t.Fatalf("last_full_sync_at = %v, want %v", st.LastFullSyncAt, full)
	}

	if err := q.UpsertPRHubSyncState(ctx, db.UpsertPRHubSyncStateParams{InstallationID: inst}); err != nil {
		t.Fatalf("upsert nothing: %v", err)
	}
	st, err = q.GetPRHubSyncState(ctx, inst)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !st.LastFullSyncAt.Time.Equal(full) || !st.BackfilledAt.Time.Equal(backfilled) {
		t.Fatalf("NULL upsert cleared values: %+v", st)
	}
}

// randomInstallationID returns an id far above real GitHub installation ids so
// fixtures never collide with other packages' rows.
func randomInstallationID() int64 {
	return 9_000_000_000 + rand.Int64N(1_000_000_000)
}
