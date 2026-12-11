import type { Agent } from "../types";

/**
 * Pooled agents have no home runtime; the server places each run on a machine
 * in the workspace pool. Older servers omit `placement_mode`, and an unknown
 * future value must not unlock pool-only UI, so only the exact string
 * "pooled" counts.
 */
export function agentPlacementMode(
  agent: Pick<Agent, "placement_mode">,
): "bound" | "pooled" {
  return agent.placement_mode === "pooled" ? "pooled" : "bound";
}
