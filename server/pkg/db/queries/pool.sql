-- name: IsPoolRuntimeEligible :one
SELECT pool_runtime_eligible(
    sqlc.arg(agent_id)::uuid,
    sqlc.arg(runtime_id)::uuid,
    sqlc.narg(originator_user_id)::uuid
)::boolean AS eligible;
