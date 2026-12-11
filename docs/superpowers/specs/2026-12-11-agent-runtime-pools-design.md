# Pooled agents: define once, run on any machine

Date: 2026-12-11
Status: Draft, awaiting approval

## Intent

Today a runnable Multica agent is bound to exactly one runtime (one computer plus one AI coding tool); an agent with no runtime cannot run. If that machine is busy or offline, the agent's runs wait for it. The goal is to **define an agent once** (instructions, skills, model, tool) and let its runs execute on **whichever machine has capacity**, so agents scale horizontally across several servers.

Two kinds of machines feed this:

- **Team servers**: shared compute (the initial case is four servers) that takes anyone's runs for any pooled agent.
- **Personal machines**: a teammate's own computer that runs *only that teammate's* runs, using their own AI tool login, for any pooled agent they are allowed to run.

Work on one issue should stay on one machine, even as it passes between agents, so the checkout, run directory, and resumable tool session are reused.

The company-side half of the goal ("define agents and rules once, share with the team") is already served by agent Access (Only me / Entire workspace / Specific people), skills, squads, and workflows. This feature removes the remaining coupling: the agent definition no longer carries a machine.

## Goals

1. An agent can be switched to **pooled** placement, after which it has no bound runtime; each run is placed on a machine at enqueue time.
2. Runtime owners can mark a machine as a **team server** or a **personal machine** (or leave it out of the pool, the default).
3. Placement follows the agreed order (below), including issue stickiness across agents.
4. Queued runs that are stranded (machine offline, or waiting on a full team server while another is free) are moved automatically.
5. Existing bound agents behave exactly as today until someone switches them.

## Non-goals (v1)

- Sharing agents or pools across workspaces.
- Moving a run that is already dispatched or running.
- Syncing run directories, checkouts, or tool sessions between machines. A run that moves starts fresh.
- Per-agent server restrictions (e.g. "this agent only on the GPU box"). All team servers serve all pooled agents whose tool they have.
- Placement based on CPU/RAM/load; capacity is measured in task slots only.
- Mobile UI.

## Anti-goals (failure even if it "works")

- A personal machine runs someone else's work, spending that person's tool quota.
- A run sits forever on an offline machine while another eligible machine is idle.
- Any behavior change for agents still in bound mode.
- Rewriting the hardened per-runtime claim path (empty-claim cache, stale-dispatch reclaim, deferred promotion, daemon notification, usage rollups). That machinery stays keyed on a concrete `runtime_id` per task.

## Current state (verified in code)

- `agent.runtime_id` binds an agent to one `agent_runtime`. `CreateAgentTask` stamps `agent_task_queue.runtime_id` from `COALESCE(agent.runtime_id, $runtime_id)`, so a caller can already supply the runtime when the agent has none.
- `ClaimAgentTask` requires `a.runtime_id = atq.runtime_id` ("a task's persisted runtime is not authority after an agent rebind") and `r.status = 'online'`. Private-runtime owner mismatches are claimable so the handler can fail them via `FailTask`.
- Claiming is per runtime: `ClaimTaskForRuntime` / `ClaimTasksForRuntimes` in `server/internal/service/task.go`, with an `EmptyClaim` cache and `ReclaimCheck` keyed by runtime ID, and `ListQueuedClaimCandidatesByRuntime`.
- `agent_runtime` has `daemon_id`, `provider`, `owner_id`, `visibility` (private/public, plus `shared_with`), `status`, and optional `max_concurrent_tasks` (migration 605). Unique on `(workspace_id, daemon_id, provider)`; custom runtime profiles add per-machine runtimes. A **machine** is the set of runtimes sharing one `daemon_id` in a workspace.
- Tasks carry `originator_user_id` and `accountable_user_id`. Chat sessions carry a `runtime_id` (migration 060).
- Task inserts that take the runtime from the agent are not only `CreateAgentTask` (called from `service/task.go`, `task_reassign.go`, `workflow_squad_handoff.go`). Also: `CreateRetryTask`, `CreateChatTask`, `CreateQuickCreateTask`, `CreateManualQuickCreateRetryTask`, `CreateDeferredChannelIssueTask`, `CreateAutopilotTask`, `CreateWakeupTask`, and `CreateDocCommentTask` (which has no runtime argument and reads only `a.runtime_id`, `doc_task.sql`).
- Since migration 251 `agent.runtime_id` may be NULL, meaning **unbound, cannot run**: `AgentReadiness` blocks it (`service/agent_ready.go:140-146`) and roughly 25 handler/service sites treat `!agent.RuntimeID.Valid` as "can't run". Pooled agents must be distinguishable from unbound ones at every such site.
- Claim prechecks beyond the SQL: `claimTask` returns `no_runtime` / `runtime_mismatch` when the agent's runtime is NULL or differs from the claiming runtime (`service/task.go:3935-3952`); the claim handlers fail the task with "agent runtime changed" (`handler/daemon.go:2725`, `:3283`); the private-runtime owner check compares against the **agent owner** (`daemon.go:2731`, `:3297`, `agent_ready.go:157`).
- Per-agent concurrency (`agent.max_concurrent_tasks`, default 6, max 50) is counted across all runtimes (`service/task.go:3955-3965`).
- The daemon-wide limit (default 20, `MULTICA_DAEMON_MAX_CONCURRENT_TASKS`) is shared by all of a daemon's runtimes and is **not reported to the server** (`internal/daemon/daemon.go:5828`, `config.go:531`).
- A task token authenticates as the **runtime owner**; the run's workspace role is the lowest of runtime owner, agent owner, and originator (`middleware/task_run.go:14-21`), and the claim payload names the runtime owner as the requesting user (`daemon.go:2748-2757`).
- Making a runtime private cancels other owners' agents' tasks (`runtime.sql:409-475`); runtime delete cancels its active tasks (`runtime.sql:477-501`); runtime GC deletes stale offline runtimes with no bound user agent (`runtime.sql:646-700`).
- Projects can have a `local_directory` resource tied to one daemon (`daemon.go:4729-4731`, `handler/project.go:529`).
- Machine-local skills on a runtime are offered to agents bound there, with per-runtime disable lists (`handler/agent_runtime_skills.go:18-29`).
- Usage invalidation trigger (migration 077) already handles `UPDATE OF runtime_id` on `agent_task_queue`.
- Session resume and previous-workdir reuse are looked up per **(agent, issue)** and already only from the **same runtime** (`daemon.go:3895, 3931, 4120, 4191`; `doc_task.go:246`). Claim serialization is per (issue, agent), not per issue. When an issue passes to a different agent, only the machine's shared repo cache (`.repos/`) carries over, not the previous agent's working directory.

## Approaches considered

| | Approach | Trade-off | Decision |
|---|---|---|---|
| A | **Place at enqueue time.** A placement step chooses a concrete runtime when the task is created and stamps `runtime_id` as today. A rebalancer moves stranded queued tasks. | Smallest change to the claim path; fewest upstream merge conflicts. Placement is a guess made before a slot frees, so a mismatch can cost up to one rebalancer interval. | **Chosen** |
| B | **Place at claim time.** Pooled tasks queue without a runtime; any eligible daemon with a free slot claims them, with head-start windows for home/personal machines. | Truest "whoever has capacity" behavior, but rewrites per-runtime caches, reclaim, notifications, deferred promotion, and the non-null-runtime assumption across the hardest code in the repo. | Rejected: risk and merge surface |
| C | **Virtual pool runtime** that agents bind to. | Reuses binding UI, but every runtime is assumed to be one real machine with one tool, an owner, status, and visibility. | Dropped |

## Design

### Concepts

- **Placement mode** on the agent: `bound` (default, today's behavior) or `pooled`.
- **Tool** of a pooled agent: what a machine must have to run it. Either a built-in `provider` (e.g. `claude`, `codex`) or a specific custom runtime profile. For bound agents this is implied by the runtime; pooled agents store it directly.
- **Pool role** of a machine: `none` (default), `team`, or `personal`. Set per machine in the UI and applied to every runtime on that machine (storage per runtime row is acceptable; see builder's calls).
- **Home runtime** of an (agent, issue) pair (or agent + chat session, or agent + doc thread): the runtime of that agent's most recent task on that issue that reached dispatch. This is where its session and worktree live. The motivating case: a ticket is delivered, goes to QA, fails, and returns to the original agent, which should pick it up on the machine that already has its workspace and tree.
- **Issue machine**: the machine of the most recent task on the issue by *any* agent. A softer preference, because only the shared repo cache carries across agents.
- Both are derived from task history, not stored separately, so they re-home naturally after a move.

### Who can set what

- Only a runtime's **owner** can set its pool role (consistent with the existing rule that only the owner can share a runtime). Setting `team` means: any member allowed to run a pooled agent may have that agent's runs execute here, using this machine's tool login.
- Switching an agent to `pooled` (and choosing its tool) follows the existing permission for editing the agent.
- Agent Access is unchanged and still decides who may run the agent; placement never widens it.

### Eligibility

Runtime `R` is eligible for task `T` of pooled agent `A` when all hold:

1. Same workspace as `A`; `R.status = 'online'` (except the offline-parking case below).
2. `R` provides `A`'s tool (provider match, or the specific custom profile).
3. `R` pool role is `team`, **or** `R` pool role is `personal` and `R.owner_id = T.originator_user_id`.

A task with no human originator (autopilot schedule, webhook, or any path where `originator_user_id` is null) is eligible only on `team` runtimes.

### Placement order (at enqueue)

1. **Home runtime (hard preference).** If this agent has a home runtime for this issue / chat session / doc thread and it is eligible, place there, **even if it is busy**: reusing the existing session and worktree (e.g. QA-failed rework) is worth waiting for. Skipped when the task is a fresh rerun (`fresh_rerun` / `force_fresh_session`).
2. **Issue machine (soft preference).** If another agent worked on this issue, and that machine has an eligible runtime for this agent's tool **with free capacity**, place there (warm repo cache). If it is full, fall through.
3. **Originator's personal machine.** If the originator has an online personal machine with an eligible runtime, place there, even if busy (it is their quota and their choice).
4. **Least-loaded team server.** Among eligible team runtimes, pick the machine with the lowest load ratio (see Load measurement). Break ties by least recently assigned.
5. **Nothing eligible online.** Park the task on the most recently seen eligible runtime (team, or the originator's personal machine) so it has a concrete `runtime_id`; the rebalancer moves it when something comes online. If no runtime has ever been eligible, fail the enqueue with a clear error ("no machine in the pool can run this agent's tool").

Placement runs inside the enqueue transaction and passes the chosen runtime to the insert via its `runtime_id` argument, with `agent.runtime_id` null for pooled agents. **Every** task insert listed under Current state goes through the same placement function; `CreateDocCommentTask` gains a runtime argument. Every site that reads `!agent.RuntimeID.Valid` as "cannot run" must treat a pooled agent as runnable when at least one runtime in the workspace is eligible for its tool (readiness reports "no machine in the pool is online" instead of "no runtime bound").

**Local directories (Claude's call).** If the issue's project has `local_directory` resources, only machines that hold one are eligible, applied before the order above. If none of those machines is eligible for the agent, the enqueue fails with a clear message instead of running somewhere else.

**Load measurement (Claude's call).** Load is computed per **machine** (all runtimes sharing a `daemon_id`), not per runtime, because the daemon limit is machine-wide. Daemons report their effective max concurrency in registration/heartbeat (new field; older daemons default to 20). The runtime-wide `max_concurrent_tasks` cap, where set, also applies.

### Rebalancer

A periodic sweep (interval ~20s, configurable) over **queued** tasks of pooled agents only:

| Situation | Action |
|---|---|
| Task's runtime is offline and the task was placed by the **home runtime** rule | After a **10-minute** grace, re-place it while excluding that machine for this placement; the run starts with a fresh session. |
| Task's runtime is the originator's **personal** machine and it is offline | After a short grace (~60s, to ride out heartbeat flaps), re-place it on team servers. |
| Task's runtime is a **team** server that is offline | After ~60s, re-place. |
| Task has waited > ~60s on a team server at capacity while another eligible team runtime has free slots | Move it to the least-loaded one. Home-runtime and personal placements are not moved for busyness. |
| Task was parked (nothing online) and an eligible runtime is now online | Re-place. |

A move is an `UPDATE ... SET runtime_id = $new WHERE id = $id AND status = 'queued' AND runtime_id = $old` (compare-and-set), followed by bumping the `EmptyClaim` version for the new runtime and notifying its daemon, exactly as an enqueue does. Every move is recorded (task event or log line) with the reason, so "why did this run land on server 3?" is answerable.

### Claim path changes

For pooled agents only (bound agents keep every existing check):

- `ClaimAgentTask` and the reclaim/candidate queries sharing its fence: replace `a.runtime_id = atq.runtime_id` with "`atq.runtime_id` is still **eligible** for this task".
- `claimTask` prechecks (`service/task.go:3935-3952`): skip `no_runtime` / `runtime_mismatch` for pooled agents; check eligibility instead.
- Claim handlers (`handler/daemon.go:2725`, `:3283`): replace the "agent runtime changed" failure with an eligibility check.
- Private-runtime owner checks (`daemon.go:2731`, `:3297`, `agent_ready.go:157`): for pooled agents, access comes from pool role (see Visibility below), not from the agent owner's access to the runtime.
- **Concurrency (Claude's call):** for pooled agents, `agent.max_concurrent_tasks` applies **per machine**, not globally, since a global cap of 6 would defeat horizontal scaling. The claim count becomes "this agent's active tasks on this machine".
- The empty-claim cache, reclaim, deferred promotion, notification, and usage machinery are unchanged.

### Visibility, revocation, delete, and GC (Claude's calls)

- **Pool role grants access for pooled agents.** A `team` runtime is usable by any pooled agent regardless of its private/public/shared setting; a `personal` runtime only by its owner's runs. Existing visibility keeps governing bound agents exactly as today.
- **Leaving the pool, changing visibility, deleting a runtime, or GC** never cancels a queued pooled task: those tasks are re-placed through the rebalancer. Running pooled tasks on a deleted runtime follow today's cancellation (the machine is gone).
- **GC exemption:** runtime GC skips runtimes whose pool role is not `none`, so a team server that is offline for a long stretch keeps its role. (Pool role must not be lost on re-registration.)

### Session resume

Already safe: resume and workdir reuse only come from the same runtime, and a moved run's new runtime differs, so it starts fresh with context from the issue thread. No change needed beyond noting the move on the run.

**Known limit for QA rework:** the daemon deletes an issue's run directories once the issue sits in a `done`/`closed`-category status unchanged for 24 hours, and 14 days after a run completes regardless (`MULTICA_GC_*`). A QA failure after that lands on the home runtime but starts without the old worktree. This feature does not change GC; teams that QA later than that can lengthen the GC settings on their servers.

### Identity and credit (decided)

Unchanged from today: a run is credited to, and authenticates as, the account signed in on the machine it runs on (the runtime owner), with its role capped at the lowest of runtime owner, agent owner, and originator. So which account a pooled run acts as depends on which machine it lands on. Team servers should be signed in with an account whose role is high enough for the agents' work.

### Machine-local skills (decided)

Pooled agents ignore skills installed locally on a machine and use only the skills attached to the agent in Multica, so the agent behaves the same wherever it lands. Bound agents keep today's behavior.

### Switching existing agents

- Bound agents are untouched. An agent settings control switches an agent to pooled: choose the tool (pre-filled from its current runtime), confirm. Its `runtime_id` is cleared; already-queued tasks keep their stamped runtime and stay claimable there under the pooled fence if eligible; otherwise the rebalancer re-places them.
- Switching back to bound requires choosing a runtime, as agent creation does today.

### UI touchpoints (web + desktop via `packages/views`)

- **Machine page / Runtimes list:** a "Pool role" control per machine: Not in pool / Team server / Personal (my runs only), owner-only, with a one-line consequence note for Team server ("anyone's runs of pooled agents will use this machine and its tool login").
- **Agent settings:** "Runs on" section: Bound to one runtime (today) or Pool, with the tool picker. In pool mode, show the eligible machines online now (team count, plus "your machine" when applicable).
- **Agent creation:** allow choosing Pool instead of a runtime.
- **Run / issue detail:** show which machine a run executed on, and a short note when a run was moved and why.
- New API fields are parsed through lenient Zod schemas with defaults (`placement_mode` defaults to `bound`, `pool_role` to `none`) so older desktop clients and newer servers interoperate.

### Data model (proposed)

- `agent.placement_mode TEXT NOT NULL DEFAULT 'bound'`; `agent.pool_provider TEXT NULL`; `agent.pool_runtime_profile_id UUID NULL`.
- `agent_runtime.pool_role TEXT NOT NULL DEFAULT 'none'` (not written by registration/heartbeat upserts, so a daemon restart never clears it).
- Index support for "eligible runtimes in a workspace by tool and pool role" and for "queued tasks of pooled agents" for the rebalancer.
- Repository migration rules apply: no foreign keys or cascades, `CREATE INDEX CONCURRENTLY` in single-statement files, idempotent DDL, cleanup registration, migration-number collision check.

### Constraints

- **Row lock order (MUL-9501):** placement runs inside enqueue, which locks `agent` first; reading candidate runtimes must not take locks stronger than `FOR KEY SHARE` on `agent_runtime`. The rebalancer locks only `agent_task_queue` rows (CAS update) and must not lock `agent_runtime` before `agent`. Ship an interleaving test for any new path that touches both.
- **Feature flag (Claude's call):** a default-off flag in `server/internal/featureflags/keys.go` gates only the UI and API for switching an agent to pooled and setting pool roles. Agents already pooled keep running if the flag is turned off, so rollback never strands them. Per repo rules, docs are written when the flag is flipped on.
- **Fork maintenance:** keep changes additive and localized (new placement and rebalancer files, narrow edits to the claim fence and enqueue sites) to limit conflicts when merging upstream.
- Workspace-scoped queries filter by `workspace_id`; handler UUID loading follows the existing loaders.

## Decided by the user

- Agents are definitions only; machines are separate from agents.
- Team servers take anyone's runs; personal machines take only their owner's runs ("contributor chooses", set per machine).
- Placement order: home machine → originator's personal machine → least-busy team server → queue for the first machine to free up.
- When an agent returns to an issue it worked before (e.g. QA failed), it goes back to the machine holding its workspace and tree.
- Runs are credited to the account signed in on the machine that runs them (today's behavior).
- Pooled agents ignore machine-local skills.
- Approach A: place at enqueue time, plus a rebalancer.

## Proposed by Claude (correct if wrong)

- Pool role is set per machine, not per agent, so teammates opt in once.
- Returning-agent runs wait for their home runtime even when it is busy; runs by a *different* agent prefer the issue's machine only when it has free capacity.
- Home-runtime runs wait ~10 minutes for an offline machine before moving and starting fresh.
- Personal-machine runs fall back to team servers when the personal machine is offline.
- Runs with no human originator use team servers only.
- Home and personal placements wait when busy; only team placements move for busyness.
- Feature flag, default off, gating only the switch-to-pooled and pool-role controls.
- Pool role overrides runtime visibility for pooled agents; leaving the pool, visibility changes, delete, and GC re-place queued pooled tasks instead of cancelling them; GC skips pool members.
- Per-agent concurrency cap applies per machine for pooled agents.
- Projects with local directories restrict placement to machines that hold one.
- Load is measured per machine; daemons start reporting their max concurrency.

## Left to the builder

- Exact rebalancer interval and grace values, and whether they are env-configurable.
- Whether pool role is stored per runtime row or on a new machine-level record.
- How "home machine" is computed efficiently (query vs. cached pointer), provided it re-homes after a move.
- How custom runtime profiles are matched across machines for pooled agents.
- Exact UI copy and layout within existing patterns.
- Test strategy, including the lock-order interleaving test and claim-fence tests modeled on `runtime_retry_binding_test.go` and `runtime_claim_access_test.go`.
