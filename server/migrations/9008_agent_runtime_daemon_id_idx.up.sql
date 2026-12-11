CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_runtime_daemon_id ON agent_runtime (daemon_id) WHERE daemon_id IS NOT NULL;
