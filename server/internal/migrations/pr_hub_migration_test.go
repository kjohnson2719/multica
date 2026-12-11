package migrations

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

const prHubMigrationTestSchema = "pr_hub_migration_test"

func TestPRHubMigrationCreatesTables(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("integration test requires Postgres at DATABASE_URL")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect to Postgres: %v", err)
	}
	defer pool.Close()

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire Postgres connection: %v", err)
	}
	defer conn.Release()

	cleanup := func() {
		_, _ = pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+prHubMigrationTestSchema+" CASCADE")
	}
	cleanup()
	t.Cleanup(cleanup)
	if _, err := conn.Exec(ctx, "CREATE SCHEMA "+prHubMigrationTestSchema); err != nil {
		t.Fatalf("create isolated migration schema: %v", err)
	}
	if _, err := conn.Exec(ctx, `SELECT set_config('search_path', $1, false)`, prHubMigrationTestSchema); err != nil {
		t.Fatalf("set isolated migration search path: %v", err)
	}

	applyMigrationFile(t, ctx, conn.Conn(), "9000_pr_hub.up.sql")
	applyMigrationFile(t, ctx, conn.Conn(), "9001_pr_hub_pull_request_state_idx.up.sql")

	for _, table := range []string{"pr_hub_pull_request", "pr_hub_hidden_repo", "pr_hub_saved_view", "pr_hub_sync_state"} {
		var exists bool
		if err := conn.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, prHubMigrationTestSchema+"."+table).Scan(&exists); err != nil {
			t.Fatalf("check table %s: %v", table, err)
		}
		if !exists {
			t.Fatalf("table %s was not created", table)
		}
	}

	const insert = `
		INSERT INTO pr_hub_pull_request (workspace_id, installation_id, repo_owner, repo_name, number, node_id, title, url, state)
		VALUES ('00000000-0000-4000-8000-000000000001', 1, 'acme', 'api', 7, 'PR_1', 'Title', 'https://example.test/acme/api/pull/7', $1)`

	assertInsertCheckViolation(t, ctx, conn, insert, "reopened")

	if _, err := conn.Exec(ctx, insert, "open"); err != nil {
		t.Fatalf("insert valid pull request: %v", err)
	}
	if _, err := conn.Exec(ctx, insert, "open"); err == nil {
		t.Fatal("duplicate (workspace_id, repo_owner, repo_name, number) insert succeeded, want unique violation")
	}

	var indexCount int
	if err := conn.QueryRow(ctx, `
		SELECT count(*) FROM pg_indexes
		WHERE schemaname = $1 AND indexname = 'pr_hub_pull_request_ws_state_idx'
	`, prHubMigrationTestSchema).Scan(&indexCount); err != nil {
		t.Fatalf("inspect index: %v", err)
	}
	if indexCount != 1 {
		t.Fatalf("pr_hub_pull_request_ws_state_idx count = %d, want 1", indexCount)
	}
}
