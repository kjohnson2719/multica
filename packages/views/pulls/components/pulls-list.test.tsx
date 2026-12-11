import { beforeEach, describe, expect, it, vi } from "vitest";
import { useMemo, useState, type ReactNode } from "react";
import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { api } from "@multica/core/api";
import { configStore } from "@multica/core/config";
import { PR_HUB_FLAG } from "@multica/core/feature-flags/keys";
import type { PullItem, PullsListResponse } from "@multica/core/types";
import { NavigationProvider, type NavigationAdapter } from "../../navigation";
import { renderWithI18n } from "../../test/i18n";
import { PullsPage } from "./pulls-page";

vi.mock("@multica/core/api", () => ({
  api: {
    listPulls: vi.fn(),
    listPullsViews: vi.fn(),
    refreshPulls: vi.fn(),
    listAgents: vi.fn().mockResolvedValue([]),
  },
}));
vi.mock("@multica/core/paths", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/paths")>()),
  useCurrentWorkspace: () => ({ id: "ws" }),
  useWorkspacePaths: () => ({
    pulls: () => "/ws/pulls",
    settings: () => "/ws/settings",
    issueDetail: (ref: string) => `/ws/issues/${ref}`,
  }),
}));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws" }));
const access = vi.hoisted(() => ({ guest: false, loading: false }));
vi.mock("@multica/core/permissions", () => ({
  useCurrentMember: () => ({
    userId: "u1",
    role: access.loading ? null : access.guest ? "guest" : "member",
    member: null,
    isLoading: access.loading,
  }),
}));

const DAY = 86_400_000;
const iso = (daysAgo: number) => new Date(Date.now() - daysAgo * DAY).toISOString();

function pr(overrides: Partial<PullItem>): PullItem {
  return {
    repo: "acme/api",
    number: 1,
    title: "A change",
    url: "https://github.com/acme/api/pull/1",
    state: "open",
    draft: false,
    author: "someone",
    author_type: "User",
    agent_name: null,
    head: "feature",
    head_sha: null,
    base: "main",
    created_at: iso(2),
    updated_at: iso(1),
    review_decision: null,
    check_status: null,
    mergeable: null,
    additions: 1,
    deletions: 1,
    changed_files: 1,
    review_requests: [],
    reviews: [],
    linked_issues: [],
    repo_in_workspace: true,
    ...overrides,
  };
}

const ITEMS = [
  pr({ number: 1, title: "Draft by octocat", draft: true, author: "octocat", updated_at: iso(1) }),
  pr({ number: 2, title: "In review", updated_at: iso(2) }),
  pr({ number: 3, title: "Approved, checks running", review_decision: "APPROVED", check_status: "PENDING" }),
  pr({ number: 4, title: "Ready", review_decision: "APPROVED", check_status: "SUCCESS", mergeable: "MERGEABLE" }),
  pr({ number: 5, title: "Failing", check_status: "FAILURE", updated_at: iso(3) }),
  pr({ number: 6, title: "Draft by someone", draft: true, author: "someone", updated_at: iso(4) }),
];

function respond(overrides: Partial<PullsListResponse> = {}) {
  vi.mocked(api.listPulls).mockReset().mockResolvedValue({
    items: ITEMS,
    viewer_login: "octocat",
    synced_at: iso(0),
    stale_repos: [],
    pending: false,
    ...overrides,
  });
}

/** A navigation adapter whose URL follows push and replace, like the real routers. */
function MemoryNavigation({ initial, children }: { initial: string; children: ReactNode }) {
  const [url, setUrl] = useState(() => new URL(initial, "https://example.test"));
  const adapter = useMemo<NavigationAdapter>(() => {
    const go = (path: string) => setUrl(new URL(path, "https://example.test"));
    return {
      pathname: url.pathname,
      searchParams: url.searchParams,
      hash: "",
      push: go,
      replace: go,
      back: vi.fn(),
      getShareableUrl: (p) => p,
    };
  }, [url]);
  return <NavigationProvider value={adapter}>{children}</NavigationProvider>;
}

function mount(path = "/ws/pulls?view=everyone") {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return renderWithI18n(
    <QueryClientProvider client={client}>
      <MemoryNavigation initial={path}>
        <PullsPage />
      </MemoryNavigation>
    </QueryClientProvider>,
  );
}

const rowTitles = () =>
  screen.getAllByRole("listitem").map((row) => within(row).getByTestId("pull-title").textContent);
const rowByTitle = (title: string) =>
  screen
    .getAllByRole("listitem")
    .find((row) => within(row).getByTestId("pull-title").textContent === title)!;
const checkboxOf = (title: string) => within(rowByTitle(title)).getByRole("checkbox");

beforeEach(() => {
  access.guest = false;
  access.loading = false;
  configStore.getState().setFeatureFlags({ [PR_HUB_FLAG]: true });
  respond();
  vi.mocked(api.listPullsViews).mockReset().mockResolvedValue([]);
});

describe("PullsPage list", () => {
  it("groups by status in GROUP_ORDER", async () => {
    mount();
    await screen.findByText("Ready");
    const headers = screen
      .getAllByRole("button", { expanded: true })
      .map((button) => button.textContent);
    expect(headers).toEqual([
      expect.stringMatching(/^Needs work\s*1$/),
      expect.stringMatching(/^Ready to merge\s*1$/),
      expect.stringMatching(/^In review\s*1$/),
      expect.stringMatching(/^Approved\s*1$/),
      expect.stringMatching(/^Drafts\s*2$/),
    ]);
    // Within a group, the most recently updated PR comes first.
    expect(rowTitles().slice(-2)).toEqual(["Draft by octocat", "Draft by someone"]);
  });

  it("shift-click selects a range", async () => {
    mount("/ws/pulls?view=everyone&group=none");
    await screen.findByText("Ready");
    const titles = rowTitles();
    fireEvent.click(checkboxOf(titles[0]!));
    fireEvent.click(rowByTitle(titles[2]!), { shiftKey: true });
    expect(checkboxOf(titles[0]!)).toHaveAttribute("aria-checked", "true");
    expect(checkboxOf(titles[1]!)).toHaveAttribute("aria-checked", "true");
    expect(checkboxOf(titles[2]!)).toHaveAttribute("aria-checked", "true");
    expect(checkboxOf(titles[3]!)).toHaveAttribute("aria-checked", "false");
    expect(screen.getByRole("toolbar")).toHaveTextContent("3 selected");
  });

  it("a shift-click range takes the anchor row's state", async () => {
    mount("/ws/pulls?view=everyone&group=none");
    await screen.findByText("Ready");
    const titles = rowTitles();
    const state = () => titles.map((title) => checkboxOf(title).getAttribute("aria-checked"));
    fireEvent.click(checkboxOf(titles[0]!));
    fireEvent.click(checkboxOf(titles[2]!), { shiftKey: true });
    expect(state().slice(0, 4)).toEqual(["true", "true", "true", "false"]);
    // Unchecking row 1 makes it the anchor; a range from it unchecks.
    fireEvent.click(checkboxOf(titles[1]!));
    fireEvent.click(checkboxOf(titles[3]!), { shiftKey: true });
    expect(state().slice(0, 4)).toEqual(["true", "false", "false", "false"]);
  });

  it("Esc closes the detail at once when the checked rows were filtered out", async () => {
    mount("/ws/pulls?view=everyone&group=none&pr=acme%2Fapi%232");
    await screen.findByText("Ready");
    fireEvent.click(checkboxOf("Ready"));
    fireEvent.change(screen.getByRole("searchbox", { name: "Search pull requests" }), {
      target: { value: "Draft" },
    });
    await waitFor(() => expect(rowTitles()).not.toContain("Ready"));
    expect(screen.getByRole("complementary")).toBeInTheDocument();
    fireEvent.keyDown(screen.getByRole("list"), { key: "Escape" });
    expect(screen.queryByRole("complementary")).toBeNull();
  });

  it("bulk bar offers drafts action only for viewer drafts", async () => {
    mount();
    await screen.findByText("Ready");
    fireEvent.click(checkboxOf("Draft by someone"));
    const bar = screen.getByRole("toolbar");
    expect(within(bar).getByRole("button", { name: /Open in tabs/ })).toBeInTheDocument();
    expect(within(bar).queryByRole("button", { name: /drafts? on GitHub/ })).toBeNull();

    fireEvent.click(checkboxOf("Draft by octocat"));
    expect(within(bar).getByRole("button", { name: "Open 1 draft on GitHub" })).toBeInTheDocument();
  });

  it("j/k moves selection", async () => {
    mount("/ws/pulls?view=everyone&group=none");
    await screen.findByText("Ready");
    const titles = rowTitles();
    const list = screen.getByRole("list");
    const current = () =>
      screen
        .getAllByRole("listitem")
        .filter((row) => row.getAttribute("aria-current") === "true")
        .map((row) => within(row).getByTestId("pull-title").textContent);

    fireEvent.keyDown(list, { key: "j" });
    expect(current()).toEqual([titles[0]]);
    fireEvent.keyDown(list, { key: "j" });
    expect(current()).toEqual([titles[1]]);
    fireEvent.keyDown(list, { key: "ArrowDown" });
    expect(current()).toEqual([titles[2]]);
    fireEvent.keyDown(list, { key: "k" });
    expect(current()).toEqual([titles[1]]);
    // The detail slot opens on the selected PR; Esc closes it.
    expect(screen.getByRole("complementary")).toHaveTextContent(titles[1]!);
    fireEvent.keyDown(list, { key: "Escape" });
    expect(current()).toEqual([]);
    expect(screen.queryByRole("complementary")).toBeNull();
  });

  it("Esc in a picker inside the detail closes the picker, not the detail", async () => {
    mount("/ws/pulls?view=everyone&group=none&pr=acme%2Fapi%232");
    await screen.findByText("Ready");
    const pane = screen.getByRole("complementary");
    fireEvent.click(within(pane).getByRole("button", { name: "Ask for a first-pass review" }));
    const search = await screen.findByPlaceholderText("Search agents");
    fireEvent.keyDown(search, { key: "Escape" });
    await waitFor(() => expect(screen.queryByPlaceholderText("Search agents")).toBeNull());
    expect(screen.getByRole("complementary")).toBeInTheDocument();
  });

  it("Esc clears the checked rows before it closes the detail", async () => {
    mount("/ws/pulls?view=everyone&group=none");
    await screen.findByText("Ready");
    const list = screen.getByRole("list");
    fireEvent.keyDown(list, { key: "j" });
    fireEvent.keyDown(list, { key: "x" });
    expect(screen.getByRole("toolbar")).toHaveTextContent("1 selected");
    fireEvent.keyDown(list, { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("toolbar")).toBeNull());
    expect(screen.getByRole("complementary")).toBeInTheDocument();
  });

  it("Esc that clears the checked rows also drops the shift-click anchor", async () => {
    mount("/ws/pulls?view=everyone&group=none");
    await screen.findByText("Ready");
    const titles = rowTitles();
    fireEvent.click(checkboxOf(titles[0]!));
    fireEvent.keyDown(screen.getByRole("list"), { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("toolbar")).toBeNull());
    // With no anchor left, a shift-click checks only its own row.
    fireEvent.click(checkboxOf(titles[2]!), { shiftKey: true });
    expect(titles.slice(0, 3).map((title) => checkboxOf(title).getAttribute("aria-checked"))).toEqual([
      "false",
      "false",
      "true",
    ]);
  });

  it.each([
    ["the close button", () => fireEvent.click(screen.getByRole("button", { name: "Close details" }))],
    [
      "Esc inside the pane",
      () => fireEvent.keyDown(screen.getByRole("button", { name: "Close details" }), { key: "Escape" }),
    ],
  ])("closing the detail with %s returns focus to the list", async (_, close) => {
    mount("/ws/pulls?view=everyone&group=none&pr=acme%2Fapi%232");
    await screen.findByText("Ready");
    screen.getByRole("button", { name: "Close details" }).focus();
    close();
    expect(screen.queryByRole("complementary")).toBeNull();
    const list = screen.getByRole("group", { name: "Pull requests" });
    expect(document.activeElement).toBe(list);
    // The list's keys keep working from where focus landed.
    fireEvent.keyDown(document.activeElement!, { key: "j" });
    expect(
      screen.getAllByRole("listitem").filter((row) => row.getAttribute("aria-current") === "true"),
    ).toHaveLength(1);
  });

  it("the detail pane starts fresh for each PR", async () => {
    respond({
      items: [
        pr({ number: 11, title: "First", updated_at: iso(1) }),
        pr({ number: 12, title: "Second", updated_at: iso(2) }),
      ],
    });
    mount("/ws/pulls?view=everyone&group=none&pr=acme%2Fapi%2311");
    await screen.findByText("Second");
    const pane = screen.getByRole("complementary");
    fireEvent.click(within(pane).getByRole("button", { name: "Ask for a first-pass review" }));
    await screen.findByPlaceholderText("Search agents");
    fireEvent.keyDown(screen.getByRole("group", { name: "Pull requests" }), { key: "j" });
    await waitFor(() => expect(screen.getByRole("complementary")).toHaveTextContent("Second"));
    expect(screen.queryByPlaceholderText("Search agents")).toBeNull();
  });

  it.each(["needs", "mine", "review"])(
    "asks to connect GitHub in %s when the viewer has no GitHub login",
    async (view) => {
      respond({ viewer_login: null });
      mount(`/ws/pulls?view=${view}`);
      expect(await screen.findByText("Connect GitHub to see your pull requests")).toBeInTheDocument();
      expect(screen.getByText("Connect GitHub").closest("a")).toHaveAttribute(
        "href",
        "/ws/settings?tab=profile",
      );
      expect(screen.queryByText("Nothing is waiting on you.")).toBeNull();
      expect(screen.queryByText("No open pull requests match.")).toBeNull();
    },
  );

  it("lists everyone's PRs without a GitHub login", async () => {
    respond({ viewer_login: null });
    mount("/ws/pulls?view=everyone");
    expect(await screen.findByText("Ready")).toBeInTheDocument();
    expect(screen.queryByText("Connect GitHub to see your pull requests")).toBeNull();
  });

  it("row menu scopes the list to the row's repo", async () => {
    respond({ items: [...ITEMS, pr({ number: 7, repo: "acme/web", title: "Web change" })] });
    mount();
    await screen.findByText("Web change");
    fireEvent.contextMenu(rowByTitle("Web change"), { clientX: 10, clientY: 10 });
    expect(await screen.findByRole("menuitem", { name: "Copy link" })).toBeInTheDocument();
    fireEvent.click(screen.getByRole("menuitem", { name: "Show only acme/web" }));
    await waitFor(() => expect(rowTitles()).toEqual(["Web change"]));
    expect(screen.getByRole("button", { name: "Show all repos" })).toBeInTheDocument();
  });

  it("status filter from URL narrows rows", async () => {
    mount("/ws/pulls?view=everyone&status=draft");
    await screen.findByText("Draft by octocat");
    expect(rowTitles().sort()).toEqual(["Draft by octocat", "Draft by someone"]);
    expect(screen.getByRole("heading", { level: 1 })).toHaveTextContent("Everyone2");
  });

  it("stale repos notice lists repos", async () => {
    respond({ stale_repos: ["acme/web", "acme/docs"] });
    mount();
    const notice = (await screen.findByText(/couldn't sync/)).closest<HTMLElement>("[role=status]")!;
    expect(notice).toHaveTextContent("2 repos couldn't sync; showing last known results");
    expect(within(notice).getByText("acme/web")).toBeInTheDocument();
    expect(within(notice).getByText("acme/docs")).toBeInTheDocument();
    fireEvent.click(within(notice).getByRole("button", { name: "Dismiss" }));
    expect(screen.queryByText(/couldn't sync/)).toBeNull();
  });

  it("shows the needs empty state when nothing waits on the viewer", async () => {
    respond({ items: [pr({ number: 9, title: "Not mine" })] });
    mount("/ws/pulls");
    expect(await screen.findByText("Nothing is waiting on you.")).toBeInTheDocument();
  });

  it("treats a repo scope as a filter for the empty state", async () => {
    respond({ items: [pr({ number: 9, title: "Not mine" })] });
    mount("/ws/pulls?repo=acme%2Fweb");
    expect(await screen.findByText("No open pull requests match.")).toBeInTheDocument();
    expect(screen.queryByText("Nothing is waiting on you.")).toBeNull();
  });

  it("shows placeholder rows while the list loads", async () => {
    vi.mocked(api.listPulls).mockReset().mockReturnValue(new Promise(() => {}));
    mount();
    expect(await screen.findByRole("status", { name: "Loading pull requests" })).toBeInTheDocument();
  });

  it("offers a retry when the list fails to load", async () => {
    vi.mocked(api.listPulls).mockReset().mockRejectedValue(new Error("boom"));
    mount();
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("Couldn't load pull requests");
    fireEvent.click(within(alert).getByRole("button", { name: "Try again" }));
    await waitFor(() => expect(api.listPulls).toHaveBeenCalledTimes(2));
  });

  it("fetches nothing until the viewer's membership is known", async () => {
    access.loading = true;
    mount();
    expect(screen.getByRole("heading", { level: 1 })).toHaveTextContent("Pull requests");
    expect(screen.queryByText("Pull requests aren't enabled in this workspace")).toBeNull();
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(api.listPulls).not.toHaveBeenCalled();
    expect(api.listPullsViews).not.toHaveBeenCalled();
  });

  it("renders a notice and fetches nothing when the hub is off", async () => {
    configStore.getState().setFeatureFlags({ [PR_HUB_FLAG]: false });
    mount();
    expect(screen.getByText("Pull requests aren't enabled in this workspace")).toBeInTheDocument();
    expect(api.listPulls).not.toHaveBeenCalled();
  });

  it("renders the same notice for guests", async () => {
    access.guest = true;
    mount();
    expect(screen.getByText("Pull requests aren't enabled in this workspace")).toBeInTheDocument();
    expect(api.listPulls).not.toHaveBeenCalled();
    expect(api.listPullsViews).not.toHaveBeenCalled();
  });
});
