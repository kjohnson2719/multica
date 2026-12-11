CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_pooled ON agent (id) WHERE placement_mode = 'pooled';
