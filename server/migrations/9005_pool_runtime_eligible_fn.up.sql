-- Single source of truth for "may this runtime run this pooled agent's task".
-- Deliberately does not check online status or capacity: placement and the
-- rebalancer check those separately.
CREATE OR REPLACE FUNCTION pool_runtime_eligible(
    p_agent_id uuid,
    p_runtime_id uuid,
    p_originator uuid
)
RETURNS boolean
LANGUAGE sql
STABLE
AS $$
    SELECT EXISTS (
        SELECT 1
        FROM agent a
        JOIN agent_runtime r ON r.workspace_id = a.workspace_id
        WHERE a.id = p_agent_id
          AND r.id = p_runtime_id
          AND a.placement_mode = 'pooled'
          AND r.daemon_id IS NOT NULL
          AND r.runtime_mode = 'local'
          AND (
              CASE
                  WHEN a.pool_runtime_profile_id IS NOT NULL
                      THEN r.profile_id = a.pool_runtime_profile_id
                  ELSE r.profile_id IS NULL AND r.provider = a.pool_provider
              END
          )
          AND (
              r.pool_role = 'team'
              OR (r.pool_role = 'personal'
                  AND p_originator IS NOT NULL
                  AND r.owner_id = p_originator)
          )
    );
$$;
