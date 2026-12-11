-- =====================
-- PR hub: pull requests
-- =====================

-- name: UpsertPRHubPullRequest :one
-- changed is true when the row is new or its content differs. A sync that only
-- bumps synced_at reports false. prev reads the row as it was before this
-- statement, since every part of a WITH query shares one snapshot.
WITH prev AS (
    SELECT p.state, p.title, p.head_sha, p.review_decision, p.check_status, p.mergeable,
        p.review_requests, p.reviews, p.gh_updated_at
    FROM pr_hub_pull_request p
    WHERE p.workspace_id = $1 AND p.repo_owner = $3 AND p.repo_name = $4 AND p.number = $5
), up AS (
    INSERT INTO pr_hub_pull_request (
        workspace_id, installation_id, repo_owner, repo_name, number, node_id,
        title, url, state, author_login, author_type, head_ref, head_sha, base_ref,
        additions, deletions, changed_files, review_decision, check_status, mergeable,
        review_requests, reviews, gh_created_at, gh_updated_at, merged_at, closed_at,
        first_review_at, synced_at
    ) VALUES (
        $1, $2, $3, $4, $5, $6,
        $7, $8, $9, $10, $11, $12, $13, $14,
        $15, $16, $17, $18, $19, $20,
        $21, $22, $23, $24, $25, $26,
        $27, now()
    )
    ON CONFLICT (workspace_id, repo_owner, repo_name, number) DO UPDATE SET
        installation_id = EXCLUDED.installation_id,
        node_id = EXCLUDED.node_id,
        title = EXCLUDED.title,
        url = EXCLUDED.url,
        state = EXCLUDED.state,
        author_login = EXCLUDED.author_login,
        author_type = EXCLUDED.author_type,
        head_ref = EXCLUDED.head_ref,
        head_sha = EXCLUDED.head_sha,
        base_ref = EXCLUDED.base_ref,
        additions = EXCLUDED.additions,
        deletions = EXCLUDED.deletions,
        changed_files = EXCLUDED.changed_files,
        review_decision = EXCLUDED.review_decision,
        check_status = EXCLUDED.check_status,
        mergeable = EXCLUDED.mergeable,
        review_requests = EXCLUDED.review_requests,
        reviews = EXCLUDED.reviews,
        gh_created_at = EXCLUDED.gh_created_at,
        gh_updated_at = EXCLUDED.gh_updated_at,
        merged_at = EXCLUDED.merged_at,
        closed_at = EXCLUDED.closed_at,
        first_review_at = EXCLUDED.first_review_at,
        synced_at = now()
    RETURNING *
)
SELECT up.*, NOT EXISTS (
    SELECT 1 FROM prev
    WHERE (prev.state, prev.title, prev.head_sha, prev.review_decision, prev.check_status, prev.mergeable,
           prev.review_requests, prev.reviews, prev.gh_updated_at)
      IS NOT DISTINCT FROM
          (up.state, up.title, up.head_sha, up.review_decision, up.check_status, up.mergeable,
           up.review_requests, up.reviews, up.gh_updated_at)
) AS changed
FROM up;

-- name: ListPRHubOpenPullRequests :many
-- Hidden repos match case-insensitively: they are stored lowercase while rows
-- keep GitHub's case. Rows of an installation no longer bound to the workspace
-- are left out; reading the upstream installation table here is allowed, the
-- hub schema itself does not reference it.
SELECT pr.* FROM pr_hub_pull_request pr
WHERE pr.workspace_id = $1
  AND pr.state IN ('open', 'draft')
  AND NOT EXISTS (
      SELECT 1 FROM pr_hub_hidden_repo h
      WHERE h.workspace_id = pr.workspace_id
        AND lower(h.repo_owner) = lower(pr.repo_owner)
        AND lower(h.repo_name) = lower(pr.repo_name)
  )
  AND EXISTS (
      SELECT 1 FROM github_installation gi
      WHERE gi.workspace_id = pr.workspace_id
        AND gi.installation_id = pr.installation_id
  )
ORDER BY pr.gh_updated_at DESC;

-- name: ListPRHubPullRequestsSince :many
-- Filters hidden repos and unbound installations as ListPRHubOpenPullRequests.
SELECT pr.* FROM pr_hub_pull_request pr
WHERE pr.workspace_id = $1
  AND (pr.gh_created_at >= sqlc.arg(since)::timestamptz
       OR pr.merged_at >= sqlc.arg(since)::timestamptz
       OR pr.first_review_at >= sqlc.arg(since)::timestamptz)
  AND NOT EXISTS (
      SELECT 1 FROM pr_hub_hidden_repo h
      WHERE h.workspace_id = pr.workspace_id
        AND lower(h.repo_owner) = lower(pr.repo_owner)
        AND lower(h.repo_name) = lower(pr.repo_name)
  )
  AND EXISTS (
      SELECT 1 FROM github_installation gi
      WHERE gi.workspace_id = pr.workspace_id
        AND gi.installation_id = pr.installation_id
  )
ORDER BY pr.gh_created_at DESC;

-- name: ListPRHubOpenNumbersForRepo :many
SELECT number FROM pr_hub_pull_request
WHERE workspace_id = $1
  AND repo_owner = $2
  AND repo_name = $3
  AND state IN ('open', 'draft');

-- name: MarkPRHubPullRequestsGone :exec
UPDATE pr_hub_pull_request
SET state = 'closed', closed_at = COALESCE(closed_at, now())
WHERE workspace_id = $1
  AND repo_owner = $2
  AND repo_name = $3
  AND number = ANY(sqlc.arg(numbers)::int[])
  AND state IN ('open', 'draft');

-- name: ClosePRHubPullRequestsOutsideRepos :many
-- Closes the installation's open rows in the workspace whose repo is not in
-- repos (lowercase "owner/name"): the App no longer sees that repo. Returns
-- the repos closed.
UPDATE pr_hub_pull_request
SET state = 'closed', closed_at = COALESCE(closed_at, now())
WHERE workspace_id = sqlc.arg(workspace_id)
  AND installation_id = sqlc.arg(installation_id)
  AND state IN ('open', 'draft')
  AND NOT (lower(repo_owner || '/' || repo_name) = ANY(sqlc.arg(repos)::text[]))
RETURNING repo_owner, repo_name;

-- name: ClosePRHubInstallationPullRequests :many
-- Closes every open row synced through a removed installation, in every
-- workspace. Returns the rows closed.
UPDATE pr_hub_pull_request
SET state = 'closed', closed_at = COALESCE(closed_at, now())
WHERE installation_id = $1
  AND state IN ('open', 'draft')
RETURNING workspace_id, repo_owner, repo_name;

-- name: GetPRHubPullRequest :one
-- Owner and name match case-insensitively, as GitHub resolves them.
SELECT * FROM pr_hub_pull_request
WHERE workspace_id = sqlc.arg('workspace_id')
  AND lower(repo_owner) = lower(sqlc.arg('repo_owner')::text)
  AND lower(repo_name) = lower(sqlc.arg('repo_name')::text)
  AND number = sqlc.arg('number')
ORDER BY synced_at DESC
LIMIT 1;

-- name: PrunePRHubHistory :execrows
DELETE FROM pr_hub_pull_request
WHERE state IN ('merged', 'closed')
  AND COALESCE(merged_at, closed_at, gh_updated_at) < sqlc.arg(before)::timestamptz;

-- =====================
-- PR hub: hidden repos
-- =====================

-- name: ListPRHubHiddenRepos :many
SELECT * FROM pr_hub_hidden_repo
WHERE workspace_id = $1
ORDER BY repo_owner, repo_name;

-- name: DeletePRHubHiddenRepos :exec
DELETE FROM pr_hub_hidden_repo
WHERE workspace_id = $1;

-- name: InsertPRHubHiddenRepo :exec
INSERT INTO pr_hub_hidden_repo (workspace_id, repo_owner, repo_name, hidden_by)
VALUES ($1, $2, $3, $4)
ON CONFLICT DO NOTHING;

-- =====================
-- PR hub: saved views
-- =====================

-- name: ListPRHubSavedViews :many
SELECT * FROM pr_hub_saved_view
WHERE workspace_id = $1
ORDER BY position, created_at;

-- name: CreatePRHubSavedView :one
INSERT INTO pr_hub_saved_view (workspace_id, created_by, name, filters, position)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: UpdatePRHubSavedView :one
UPDATE pr_hub_saved_view
SET name = COALESCE(sqlc.narg(name), name),
    filters = COALESCE(sqlc.narg(filters), filters),
    position = COALESCE(sqlc.narg(position), position),
    updated_at = now()
WHERE id = sqlc.arg(id) AND workspace_id = sqlc.arg(workspace_id)
RETURNING *;

-- name: DeletePRHubSavedView :execrows
DELETE FROM pr_hub_saved_view
WHERE id = $1 AND workspace_id = $2;

-- name: GetPRHubSavedView :one
SELECT * FROM pr_hub_saved_view
WHERE id = $1 AND workspace_id = $2;

-- =====================
-- PR hub: sync state
-- =====================

-- name: GetPRHubSyncState :one
SELECT * FROM pr_hub_sync_state
WHERE installation_id = $1;

-- name: UpsertPRHubSyncState :exec
INSERT INTO pr_hub_sync_state (installation_id, last_full_sync_at, backfilled_at)
VALUES ($1, $2, $3)
ON CONFLICT (installation_id) DO UPDATE SET
    last_full_sync_at = COALESCE(EXCLUDED.last_full_sync_at, pr_hub_sync_state.last_full_sync_at),
    backfilled_at = COALESCE(EXCLUDED.backfilled_at, pr_hub_sync_state.backfilled_at);

-- name: ListPRHubUnbackfilledInstallations :many
-- Reads the upstream installation table; the hub schema itself does not depend on it.
SELECT DISTINCT gi.installation_id
FROM github_installation gi
LEFT JOIN pr_hub_sync_state s ON s.installation_id = gi.installation_id
WHERE s.backfilled_at IS NULL
ORDER BY gi.installation_id;

-- name: ListPRHubInstallations :many
-- Every installation bound to at least one workspace, for the periodic sweep.
SELECT DISTINCT installation_id FROM github_installation
ORDER BY installation_id;

-- name: ListPRHubWorkspacesForInstallation :many
SELECT workspace_id FROM github_installation
WHERE installation_id = $1
ORDER BY created_at, id;

-- name: GetPRHubNewestSync :one
SELECT max(synced_at)::timestamptz AS newest_synced_at
FROM pr_hub_pull_request
WHERE workspace_id = $1;

-- =====================
-- PR hub: linked issues
-- =====================

-- name: ListPRHubLinkedIssues :many
-- Issues linked to pull requests through the upstream GitHub link tables, keyed
-- by the pull request's repo and number. Issues in private projects the caller
-- cannot see are left out, as in ListIssuePullRequestSummaries.
SELECT
    pr.repo_owner, pr.repo_name, pr.pr_number,
    i.id AS issue_id, i.number AS issue_number, i.title AS issue_title, i.status AS issue_status
FROM github_pull_request pr
JOIN issue_pull_request ipr ON ipr.pull_request_id = pr.id
JOIN issue i ON i.id = ipr.issue_id
WHERE pr.workspace_id = sqlc.arg('workspace_id')
  AND i.workspace_id = sqlc.arg('workspace_id')
  AND (sqlc.narg('hidden_project_ids')::uuid[] IS NULL OR NOT (COALESCE(i.project_id, '00000000-0000-0000-0000-000000000000'::uuid) = ANY(sqlc.narg('hidden_project_ids')::uuid[])))
ORDER BY i.number;
