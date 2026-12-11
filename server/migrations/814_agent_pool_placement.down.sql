ALTER TABLE agent
    DROP COLUMN IF EXISTS pool_runtime_profile_id,
    DROP COLUMN IF EXISTS pool_provider,
    DROP COLUMN IF EXISTS placement_mode;
