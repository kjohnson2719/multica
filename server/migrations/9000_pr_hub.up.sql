CREATE TABLE IF NOT EXISTS pr_hub_pull_request (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id UUID NOT NULL,
    installation_id BIGINT NOT NULL,
    repo_owner TEXT NOT NULL,
    repo_name TEXT NOT NULL,
    number INT NOT NULL,
    node_id TEXT NOT NULL,
    title TEXT NOT NULL,
    url TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('open', 'draft', 'merged', 'closed')),
    author_login TEXT,
    author_type TEXT,
    head_ref TEXT,
    head_sha TEXT,
    base_ref TEXT,
    additions INT NOT NULL DEFAULT 0,
    deletions INT NOT NULL DEFAULT 0,
    changed_files INT NOT NULL DEFAULT 0,
    review_decision TEXT,
    check_status TEXT,
    mergeable TEXT,
    review_requests JSONB NOT NULL DEFAULT '[]',
    reviews JSONB NOT NULL DEFAULT '[]',
    gh_created_at TIMESTAMPTZ,
    gh_updated_at TIMESTAMPTZ,
    merged_at TIMESTAMPTZ,
    closed_at TIMESTAMPTZ,
    first_review_at TIMESTAMPTZ,
    synced_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, repo_owner, repo_name, number)
);

CREATE TABLE IF NOT EXISTS pr_hub_hidden_repo (
    workspace_id UUID NOT NULL,
    repo_owner TEXT NOT NULL,
    repo_name TEXT NOT NULL,
    hidden_by UUID NOT NULL,
    hidden_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, repo_owner, repo_name)
);

CREATE TABLE IF NOT EXISTS pr_hub_saved_view (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id UUID NOT NULL,
    created_by UUID NOT NULL,
    name TEXT NOT NULL,
    filters JSONB NOT NULL DEFAULT '{}',
    position INT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS pr_hub_sync_state (
    installation_id BIGINT PRIMARY KEY,
    last_full_sync_at TIMESTAMPTZ,
    backfilled_at TIMESTAMPTZ
);
