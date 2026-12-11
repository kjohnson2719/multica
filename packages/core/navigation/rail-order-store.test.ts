// @vitest-environment node
import { beforeEach, describe, expect, it } from "vitest";
import { RAIL_SPACES } from "../paths/spaces";
import { resolveRailOrder, useRailOrderStore } from "./rail-order-store";

describe("resolveRailOrder", () => {
  it("uses the default order until the user reorders", () => {
    expect(resolveRailOrder(null)).toEqual(RAIL_SPACES);
  });

  it("inserts Docs into a saved layout from before Docs existed", () => {
    expect(
      resolveRailOrder(["chat", "inbox", "work", "team", "autopilots"]),
    ).toEqual(["chat", "pulls", "docs", "work", "team", "autopilots"]);
  });

  it("places PRs right after Chat in a saved layout from before PRs existed", () => {
    expect(
      resolveRailOrder(["team", "chat", "work", "docs", "autopilots"]),
    ).toEqual(["team", "chat", "pulls", "work", "docs", "autopilots"]);
  });

  it("keeps a saved order", () => {
    const saved = ["chat", "work", "docs", "team", "autopilots", "pulls"];
    expect(resolveRailOrder(saved)).toEqual(saved);
  });

  it("drops unknown and repeated ids", () => {
    expect(
      resolveRailOrder([
        "chat",
        "settings",
        3,
        "chat",
        "work",
        "docs",
        "team",
        "autopilots",
        "pulls",
      ]),
    ).toEqual(["chat", "work", "docs", "team", "autopilots", "pulls"]);
  });

  it("drops the retired Inbox space from an order saved before it moved into Work", () => {
    expect(
      resolveRailOrder(["chat", "inbox", "work", "docs", "team", "autopilots", "pulls"]),
    ).toEqual(["chat", "work", "docs", "team", "autopilots", "pulls"]);
  });

  it("puts a space missing from the saved order after its default neighbour", () => {
    expect(resolveRailOrder(["chat", "autopilots", "work"])).toEqual([
      "chat",
      "pulls",
      "docs",
      "team",
      "autopilots",
      "work",
    ]);
    // Work leads the default order, so a saved order without it starts with it.
    expect(resolveRailOrder(["team", "chat", "autopilots"])).toEqual([
      "work",
      "team",
      "chat",
      "pulls",
      "docs",
      "autopilots",
    ]);
  });
});

describe("useRailOrderStore", () => {
  beforeEach(() => {
    useRailOrderStore.setState({ order: null });
  });

  it("saves a custom order", () => {
    const order = ["work", "docs", "team", "chat", "pulls", "autopilots"] as const;
    useRailOrderStore.getState().setOrder(order);
    expect(useRailOrderStore.getState().order).toEqual(order);
  });

  it("forgets the order once it is back to the default", () => {
    useRailOrderStore
      .getState()
      .setOrder(["team", "work", "docs", "chat", "pulls", "autopilots"]);
    useRailOrderStore.getState().setOrder(RAIL_SPACES);
    expect(useRailOrderStore.getState().order).toBeNull();
  });
});
