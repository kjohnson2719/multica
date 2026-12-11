// @vitest-environment node
import { describe, expect, it } from "vitest";
import type { Agent } from "../types";
import { agentPlacementMode } from "./placement";

const agent = (extra: Record<string, unknown>) => extra as unknown as Agent;

describe("agentPlacementMode", () => {
  it("treats a missing field (older server) as bound", () => {
    expect(agentPlacementMode(agent({}))).toBe("bound");
  });
  it("returns pooled only for pooled", () => {
    expect(agentPlacementMode(agent({ placement_mode: "pooled" }))).toBe("pooled");
    expect(agentPlacementMode(agent({ placement_mode: "bound" }))).toBe("bound");
  });
  it.each(["cluster", "", null, 1])("falls back to bound for unknown value %j", (v) => {
    expect(agentPlacementMode(agent({ placement_mode: v }))).toBe("bound");
  });
});
