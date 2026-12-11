import type { Agent } from "../types";
import { agentPlacementMode } from "./placement";

/**
 * Treat the additive server signal and the legacy runtime id as one invariant.
 * New servers expose `runtime_bound`; older servers only expose a non-empty
 * `runtime_id`. Requiring both available signals also fails closed if a partial
 * response ever carries contradictory data.
 *
 * A pooled agent never has a runtime of its own (`runtime_id` is empty) yet it
 * is runnable: the server places each run on a pool machine. It counts as bound.
 */
export function isAgentRuntimeBound(
  agent: Pick<Agent, "runtime_id" | "runtime_bound" | "placement_mode">,
): boolean {
  if (agentPlacementMode(agent) === "pooled") return true;
  return (
    agent.runtime_bound !== false &&
    (agent.runtime_id ?? "").trim().length > 0
  );
}
