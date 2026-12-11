package prhub

import (
	"context"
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
	ws := pgUUID(uuid.New())
	t.Cleanup(func() {
		for _, tbl := range []string{"pr_hub_pull_request", "pr_hub_hidden_repo"} {
			_, _ = pool.Exec(ctx, "DELETE FROM "+tbl+" WHERE workspace_id = $1", ws)
		}
	})

	now := time.Now()
	pr := func(owner, name string, number int32, title string) db.UpsertPRHubPullRequestParams {
		return db.UpsertPRHubPullRequestParams{
			WorkspaceID:    ws,
			InstallationID: 1,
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
	for _, p := range []db.UpsertPRHubPullRequestParams{first, pr("acme", "api", 2, "second"), pr("acme", "web", 1, "web")} {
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
