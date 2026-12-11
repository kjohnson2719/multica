import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { api } from "@multica/core/api";
import { configStore } from "@multica/core/config";
import { PR_HUB_FLAG } from "@multica/core/feature-flags/keys";
import type { PullsInsights, PullsInsightsWeek } from "@multica/core/types";
import { iso, mountPullsPage, pullFixture as pr, sizeCharts } from "../../test/pulls";

vi.mock("@multica/core/api", () => ({
  api: {
    listPulls: vi.fn(),
    listPullsViews: vi.fn(),
    getPullsInsights: vi.fn(),
  },
}));
vi.mock("@multica/core/paths", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/paths")>()),
  useCurrentWorkspace: () => ({ id: "ws" }),
  useWorkspacePaths: () => ({ pulls: () => "/ws/pulls" }),
}));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws" }));
vi.mock("@multica/core/permissions", () => ({
  useCurrentMember: () => ({ userId: "u1", role: "member", member: null, isLoading: false }),
}));

const ITEMS = [
  pr({ number: 1, author: "octocat", created_at: iso(0.5), review_requests: [{ login: "hubot" }] }),
  pr({ number: 2, author: "octocat", created_at: iso(2), review_requests: [{ login: "hubot" }] }),
  pr({ number: 3, author: "octocat", created_at: iso(10), draft: true }),
  pr({ number: 4, author: "monalisa", created_at: iso(40), review_requests: [{ login: "octocat" }] }),
  pr({ repo: "acme/web", number: 5, author: "monalisa", created_at: iso(5) }),
];

const week = (i: number, fields: Partial<PullsInsightsWeek> = {}): PullsInsightsWeek => ({
  week_start: new Date(Date.UTC(2026, 9, 19 + i * 7)).toISOString(),
  opened: 0,
  merged: 0,
  median_first_review_hours: null,
  ...fields,
});

const INSIGHTS: PullsInsights = {
  weeks: Array.from({ length: 8 }, (_, i) =>
    week(i, { opened: i + 2, merged: i + 1, median_first_review_hours: i === 0 ? null : 5 + i / 10 }),
  ),
  headline: {
    open: 5,
    drafts: 1,
    open_over_week: 2,
    median_first_review_hours: 7.4,
    prev_median_first_review_hours: 6.9,
    merged_this_week: 4,
    merged_last_week: 2,
  },
};

const tile = (label: string) =>
  within(screen.getByRole("region", { name: "Headline numbers" }))
    .getByText(label)
    .closest("[data-slot=insights-tile]") as HTMLElement;

let restoreCharts = () => {};
afterEach(() => restoreCharts());

beforeEach(() => {
  restoreCharts = sizeCharts();
  configStore.getState().setFeatureFlags({ [PR_HUB_FLAG]: true });
  vi.mocked(api.listPulls).mockReset().mockResolvedValue({
    items: ITEMS,
    viewer_login: "octocat",
    synced_at: iso(0),
    stale_repos: [],
    pending: false,
  });
  vi.mocked(api.listPullsViews).mockReset().mockResolvedValue([]);
  vi.mocked(api.getPullsInsights).mockReset().mockResolvedValue(INSIGHTS);
});

describe("insights view", () => {
  it("insights shows headline values", async () => {
    mountPullsPage("/ws/pulls?view=insights");
    await screen.findByText("Open pull requests");

    expect(tile("Open pull requests")).toHaveTextContent("5");
    expect(tile("Open pull requests")).toHaveTextContent("Including 1 draft");

    const review = within(tile("Median time to first review"));
    expect(review.getByText("7.4h")).toBeInTheDocument();
    // Slower first reviews are worse, so an increase reads as a regression.
    expect(review.getByRole("img", { name: "Up, worse" })).toBeInTheDocument();
    expect(review.getByText("0.5h vs last week")).toBeInTheDocument();

    const merged = within(tile("Merged this week"));
    expect(merged.getByText("4")).toBeInTheDocument();
    expect(merged.getByRole("img", { name: "Up, better" })).toBeInTheDocument();
    expect(merged.getByText("2 vs last week")).toBeInTheDocument();

    expect(tile("Open longer than a week")).toHaveTextContent("2");
    expect(tile("Open longer than a week")).toHaveTextContent("Oldest 5w");
  });

  it("draws the trends and today's breakdowns", async () => {
    mountPullsPage("/ws/pulls?view=insights");
    const flow = await screen.findByRole("figure", { name: "Opened and merged per week" });
    // A legend, plus each line's last value as an end label.
    await waitFor(() => expect(within(flow).getByText("Opened 9")).toBeInTheDocument());
    expect(within(flow).getByText("Merged 8")).toBeInTheDocument();
    expect(within(flow).getByText("Opened")).toBeInTheDocument();
    expect(within(flow).getByText("Merged")).toBeInTheDocument();
    expect(within(flow).getByText("Oct 19")).toBeInTheDocument();

    // Merged is dashed so the two lines differ by more than lightness, and
    // the legend swatches show the same line styles.
    const curves = [...flow.querySelectorAll("path.recharts-line-curve")];
    expect(curves.map((curve) => curve.getAttribute("stroke-dasharray"))).toEqual([null, "4 3"]);
    const swatch = (name: string) =>
      within(flow).getByText(name).querySelector("svg line")!;
    expect(swatch("Opened")).not.toHaveAttribute("stroke-dasharray");
    expect(swatch("Merged")).toHaveAttribute("stroke-dasharray", "3 2");

    // Hovering near the last week shows that week's values for both series.
    fireEvent.mouseMove(flow.querySelector(".recharts-wrapper")!, { clientX: 500, clientY: 100 });
    const tip = (await within(flow).findByText("Week of Dec 7")).parentElement!;
    expect(tip).toHaveTextContent("Week of Dec 7Opened9Merged8");

    const review = screen.getByRole("figure", { name: "Median time to first review" });
    expect(within(review).getByText("Median 5.7h")).toBeInTheDocument();
    // The review tooltip carries the unit.
    fireEvent.mouseMove(review.querySelector(".recharts-wrapper")!, { clientX: 500, clientY: 100 });
    const reviewTip = (await within(review).findByText("Week of Dec 7")).parentElement!;
    expect(reviewTip).toHaveTextContent("Week of Dec 7Median5.7h");

    // One open PR per age bucket; the two past a week take the second colour.
    const age = screen.getByRole("figure", { name: "How long open PRs have been open" });
    expect(within(age).getByText("1–4w")).toBeInTheDocument();
    const fills = [...age.querySelectorAll(".recharts-bar-rectangle path")].map((bar) =>
      bar.getAttribute("fill"),
    );
    expect(fills).toEqual([
      "var(--chart-1)",
      "var(--chart-1)",
      "var(--chart-1)",
      "var(--chart-2)",
      "var(--chart-2)",
    ]);

    // Pending requests per reviewer, most first.
    const load = screen.getByRole("figure", { name: "Reviews waiting, per reviewer" });
    const names = [...load.querySelectorAll(".recharts-yAxis-tick-labels text")].map(
      (tick) => tick.textContent,
    );
    expect(names).toEqual(["hubot", "octocat"]);
    // Reviewers are not a drill-down, so their names are not buttons.
    expect(within(load).queryByRole("button")).toBeNull();
    // A bar's tooltip names its row and the series.
    fireEvent.mouseMove(load.querySelector(".recharts-wrapper")!, { clientX: 300, clientY: 10 });
    await within(load).findByText("Reviews waiting");
    expect(load.querySelector(".recharts-tooltip-wrapper")).toHaveTextContent("hubotReviews waiting2");
  });

  it("compares medians as shown and hides a zero draft count", async () => {
    vi.mocked(api.getPullsInsights).mockResolvedValue({
      ...INSIGHTS,
      headline: {
        ...INSIGHTS.headline,
        drafts: 0,
        median_first_review_hours: 7.44,
        prev_median_first_review_hours: 7.36,
      },
    });
    mountPullsPage("/ws/pulls?view=insights");
    await screen.findByText("Open pull requests");
    // Both show as 7.4h, so the change reads as none rather than 0.1h.
    const review = within(tile("Median time to first review"));
    expect(review.getByText("7.4h")).toBeInTheDocument();
    expect(review.getByText("Same as last week")).toBeInTheDocument();
    expect(review.queryByRole("img")).toBeNull();
    expect(tile("Open pull requests")).not.toHaveTextContent(/Including/);
  });

  it("says when a week matched the last and hides the change without history", async () => {
    vi.mocked(api.getPullsInsights).mockResolvedValue({
      ...INSIGHTS,
      headline: {
        ...INSIGHTS.headline,
        prev_median_first_review_hours: null,
        merged_this_week: 3,
        merged_last_week: 3,
      },
    });
    mountPullsPage("/ws/pulls?view=insights");
    await screen.findByText("Open pull requests");
    expect(within(tile("Merged this week")).getByText("Same as last week")).toBeInTheDocument();
    expect(within(tile("Median time to first review")).queryByRole("img")).toBeNull();
    expect(within(tile("Median time to first review")).queryByText(/vs last week/)).toBeNull();
  });

  it("scopes to the repo param", async () => {
    mountPullsPage("/ws/pulls?view=insights&repo=acme%2Fweb");
    await screen.findByText("Open pull requests");
    expect(api.getPullsInsights).toHaveBeenCalledWith("acme/web");
    // The oldest age comes from the scoped repo's open PRs only.
    expect(tile("Open longer than a week")).toHaveTextContent("Oldest 5d");
  });

  it("author bar click navigates to everyone with author", async () => {
    const { params } = mountPullsPage("/ws/pulls?view=insights&repo=acme%2Fapi");
    const chart = await screen.findByRole("figure", { name: "Open PRs per author" });
    await waitFor(() =>
      expect(chart.querySelectorAll(".recharts-bar-rectangle path").length).toBeGreaterThan(0),
    );
    // Bars follow the count, most first: octocat (3), then monalisa (1).
    expect(within(chart).getByText("octocat (you)")).toBeInTheDocument();
    fireEvent.click(chart.querySelectorAll(".recharts-bar-rectangle path")[0]!);
    await waitFor(() => expect(params().get("view")).toBe("everyone"));
    expect(params().get("author")).toBe("octocat");
    expect(params().get("repo")).toBe("acme/api");
  });

  it("opens an author's PRs from the keyboard", async () => {
    const { params } = mountPullsPage("/ws/pulls?view=insights&repo=acme%2Fapi");
    const chart = await screen.findByRole("figure", { name: "Open PRs per author" });
    const monalisa = await within(chart).findByRole("button", { name: "monalisa, 1 open PR" });
    expect(within(chart).getByRole("button", { name: "octocat (you), 3 open PRs" })).toHaveAttribute(
      "tabindex",
      "0",
    );
    fireEvent.keyDown(monalisa, { key: "Enter" });
    await waitFor(() => expect(params().get("author")).toBe("monalisa"));
    expect(params().get("view")).toBe("everyone");
    expect(params().get("repo")).toBe("acme/api");
  });

  it("keeps the Others row out of the drill-down", async () => {
    const authors = ["a1", "a2", "a3", "a4", "a5", "a6", "a7"];
    vi.mocked(api.listPulls).mockResolvedValue({
      items: authors.map((author, i) => pr({ number: i + 1, author })),
      viewer_login: "octocat",
      synced_at: iso(0),
      stale_repos: [],
      pending: false,
    });
    mountPullsPage("/ws/pulls?view=insights");
    const chart = await screen.findByRole("figure", { name: "Open PRs per author" });
    expect(await within(chart).findAllByRole("button")).toHaveLength(6);
    const others = within(chart).getByText("Others");
    expect(others).not.toHaveAttribute("role");
    expect(others).not.toHaveAttribute("tabindex");
  });

  it("opens an author's PRs with Space too", async () => {
    const { params } = mountPullsPage("/ws/pulls?view=insights");
    const chart = await screen.findByRole("figure", { name: "Open PRs per author" });
    fireEvent.keyDown(await within(chart).findByRole("button", { name: /^octocat/ }), { key: " " });
    await waitFor(() => expect(params().get("author")).toBe("octocat"));
  });

  it("empty history shows notice", async () => {
    vi.mocked(api.getPullsInsights).mockResolvedValue({
      ...INSIGHTS,
      weeks: Array.from({ length: 8 }, (_, i) => week(i)),
    });
    mountPullsPage("/ws/pulls?view=insights");
    expect(
      await screen.findByText("Trends appear after the first sync collects history"),
    ).toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "Opened and merged per week" })).toBeNull();
    expect(screen.queryByRole("heading", { name: "Median time to first review" })).toBeNull();
    // Today's numbers come from the open PRs, so the bar charts still show.
    expect(screen.getByRole("heading", { name: "Open PRs per author" })).toBeInTheDocument();
  });

  it("offers a retry when insights fail to load", async () => {
    vi.mocked(api.getPullsInsights).mockRejectedValue(new Error("boom"));
    mountPullsPage("/ws/pulls?view=insights");
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("Couldn't load insights");
    vi.mocked(api.getPullsInsights).mockResolvedValue(INSIGHTS);
    fireEvent.click(within(alert).getByRole("button", { name: "Try again" }));
    expect(await screen.findByText("Open pull requests")).toBeInTheDocument();
  });
});
