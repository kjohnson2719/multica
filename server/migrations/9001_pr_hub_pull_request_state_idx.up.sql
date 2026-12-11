CREATE INDEX CONCURRENTLY IF NOT EXISTS pr_hub_pull_request_ws_state_idx ON pr_hub_pull_request (workspace_id, state);
