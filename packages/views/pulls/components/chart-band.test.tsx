import { beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { api } from "@multica/core/api";
import { configStore } from "@multica/core/config";
import { PR_HUB_FLAG } from "@multica/core/feature-flags/keys";
import { iso, mountPullsPage, pullFixture as pr } from "../../test/pulls";

vi.mock("@multica/core/api", () => ({
  api: {
    listPulls: vi.fn(),
    listPullsViews: vi.fn(),
    listAgents: vi.fn().mockResolvedValue([]),
  },
}));
vi.mock("@multica/core/paths", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/paths")>()),
  useCurrentWorkspace: () => ({ id: "ws" }),
  useWorkspacePaths: () => ({
    pulls: () => "/ws/pulls",
    issueDetail: (ref: string) => `/ws/issues/${ref}`,
  }),
}));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws" }));
vi.mock("@multica/core/permissions", () => ({
  useCurrentMember: () => ({ userId: "u1", role: "member", member: null, isLoading: false }),
}));

const ITEMS = [
  pr({ number: 1, title: "Draft", draft: true, created_at: iso(1.5) }),
  pr({ number: 2, title: "In review", created_at: iso(3) }),
  pr({ number: 3, title: "Failing", check_status: "FAILURE", created_at: iso(0.5) }),
  pr({ number: 4, title: "Also failing", check_status: "FAILURE", created_at: iso(2) }),
  pr({
    repo: "acme/web",
    number: 9,
    title: "Ready",
    review_decision: "APPROVED",
    check_status: "SUCCESS",
    mergeable: "MERGEABLE",
    created_at: iso(20),
    reviews: [{ login: "octocat", state: "APPROVED", submitted_at: iso(19) }],
  }),
];

const titles = () => screen.getAllByTestId("pull-title").map((el) => el.textContent);
const band = () => screen.getByRole("region", { name: "Status of 5 open PRs" });
const legend = (name: string) =>
  within(within(band()).getByRole("group", { name: "Legend" })).getByRole("button", { name });

beforeEach(() => {
  window.localStorage.clear();
  configStore.getState().setFeatureFlags({ [PR_HUB_FLAG]: true });
  vi.mocked(api.listPulls).mockReset().mockResolvedValue({
    items: ITEMS,
    viewer_login: "octocat",
    synced_at: iso(0),
    stale_repos: [],
    pending: false,
  });
  vi.mocked(api.listPullsViews).mockReset().mockResolvedValue([]);
});

describe("chart band", () => {
  it("band segment click sets status group", async () => {
    const { params } = mountPullsPage("/ws/pulls?view=everyone");
    await screen.findByRole("region", { name: "Status of 5 open PRs" });

    const mix = within(band()).getByRole("group", { name: "Status mix" });
    // Segments follow GROUP_ORDER and skip empty groups.
    expect(within(mix).getAllByRole("button").map((b) => b.getAttribute("aria-label"))).toEqual([
      "Needs work, 2 PRs, 40% of this view",
      "Ready to merge, 1 PR, 20% of this view",
      "In review, 1 PR, 20% of this view",
      "Drafts, 1 PR, 20% of this view",
    ]);

    fireEvent.click(within(mix).getByRole("button", { name: /^Needs work/ }));
    await waitFor(() => expect(params().get("status")).toBe("group:needs_work"));
    expect(titles()).toEqual(["Failing", "Also failing"]);
    // The band counts the view before the status filter, so every group stays.
    expect(legend("Needs work, 2 PRs")).toHaveAttribute("aria-pressed", "true");
    expect(legend("Drafts, 1 PR")).toHaveAttribute("aria-pressed", "false");

    // Clicking the active group again clears the filter.
    fireEvent.click(legend("Needs work, 2 PRs"));
    await waitFor(() => expect(params().get("status")).toBeNull());
    expect(titles()).toHaveLength(5);

    fireEvent.click(legend("Drafts, 1 PR"));
    await waitFor(() => expect(params().get("status")).toBe("group:drafts"));
    fireEvent.click(within(band()).getByRole("button", { name: "Show all statuses" }));
    await waitFor(() => expect(params().get("status")).toBeNull());
  });

  it("shows the median age, the oldest PR and the unreviewed count", async () => {
    mountPullsPage("/ws/pulls?view=everyone");
    await screen.findByRole("region", { name: "Status of 5 open PRs" });
    const stats = within(band());
    expect(stats.getByText("Median age").nextSibling).toHaveTextContent("2d");
    expect(stats.getByText("Oldest").nextSibling).toHaveTextContent("2w");
    expect(stats.getByText("Oldest").nextSibling).toHaveTextContent("acme/web #9");
    // Drafts, reviewed PRs and PRs under a day old don't count.
    expect(stats.getByText("No review after a day").nextSibling).toHaveTextContent("2");
  });

  it("band hidden when detail open", async () => {
    mountPullsPage("/ws/pulls?view=everyone&pr=acme%2Fapi%232");
    await screen.findByText("In review", { selector: "[data-testid=pull-title]" });
    expect(screen.queryByRole("region", { name: /^Status of/ })).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Close details" }));
    expect(await screen.findByRole("region", { name: "Status of 5 open PRs" })).toBeInTheDocument();
  });

  it("hides with the Charts toggle", async () => {
    mountPullsPage("/ws/pulls?view=everyone");
    await screen.findByRole("region", { name: "Status of 5 open PRs" });
    fireEvent.click(screen.getByRole("button", { name: "Charts" }));
    expect(screen.queryByRole("region", { name: /^Status of/ })).toBeNull();
  });
});
