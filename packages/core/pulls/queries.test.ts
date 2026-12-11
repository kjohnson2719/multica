// @vitest-environment node
import { describe, expect, it } from "vitest";
import type { PullsListResponse } from "../types";
import { PENDING_POLL_MS, pullsListOptions } from "./queries";

function intervalFor(data: Partial<PullsListResponse> | undefined) {
  const interval = pullsListOptions("ws").refetchInterval;
  if (typeof interval !== "function") throw new Error("refetchInterval is not a function");
  return interval({ state: { data } } as unknown as Parameters<typeof interval>[0]);
}

describe("pullsListOptions", () => {
  it("polls while a sync is pending", () => {
    expect(intervalFor({ pending: true })).toBe(PENDING_POLL_MS);
  });

  it("stops polling once nothing is pending", () => {
    expect(intervalFor({ pending: false })).toBe(false);
    expect(intervalFor(undefined)).toBe(false);
  });
});
