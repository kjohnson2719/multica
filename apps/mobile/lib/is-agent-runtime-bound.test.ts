// @vitest-environment node
import { describe, expect, it } from "vitest";
import { isAgentRuntimeBound } from "./is-agent-runtime-bound";

describe("isAgentRuntimeBound", () => {
  it("requires a runtime for a bound agent", () => {
    expect(isAgentRuntimeBound({ runtime_id: "rt-1", runtime_bound: true })).toBe(true);
    expect(isAgentRuntimeBound({ runtime_id: "", runtime_bound: false })).toBe(false);
    // Older servers: no runtime_bound, so an empty runtime_id decides.
    expect(isAgentRuntimeBound({ runtime_id: "" })).toBe(false);
  });

  // Agent pools: a pooled agent has no runtime of its own and runs on a pool
  // machine, so chat, mentions and assignment must not treat it as unbound.
  it("counts a pooled agent as able to run", () => {
    expect(
      isAgentRuntimeBound({ runtime_id: "", runtime_bound: true, placement_mode: "pooled" }),
    ).toBe(true);
    expect(isAgentRuntimeBound({ runtime_id: "", placement_mode: "pooled" })).toBe(true);
    // Only the exact value unlocks it.
    expect(isAgentRuntimeBound({ runtime_id: "", placement_mode: "future" as "bound" })).toBe(false);
  });
});
