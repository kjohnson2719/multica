import { beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, screen, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { api } from "@multica/core/api";
import type { PullItem } from "@multica/core/types";
import { NavigationProvider, type NavigationAdapter } from "../../navigation";
import { renderWithI18n } from "../../test/i18n";
import { PullsPanel } from "./pulls-panel";

vi.mock("@multica/core/api", () => ({
  api: {
    listPulls: vi.fn(),
    listPullsViews: vi.fn(),
    listPullsHiddenRepos: vi.fn(),
    setPullsHiddenRepos: vi.fn(),
    createPullsView: vi.fn(),
    refreshPulls: vi.fn(),
  },
}));
vi.mock("@multica/core/paths", () => ({
  useCurrentWorkspace: () => ({ id: "ws" }),
  useWorkspacePaths: () => ({
    pulls: () => "/ws/pulls",
    settings: () => "/ws/settings",
  }),
}));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws" }));
const member = vi.hoisted(() => ({ role: "member" as string | null }));
vi.mock("@multica/core/permissions", () => ({
  useCurrentMember: () => ({ userId: "u1", role: member.role, member: null, isLoading: false }),
}));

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
    created_at: "2026-12-10T00:00:00Z",
    updated_at: "2026-12-10T00:00:00Z",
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
  pr({ number: 1, repo: "acme/api", review_requests: [{ login: "octocat" }] }),
  pr({ number: 2, repo: "acme/api", author: "octocat", review_decision: "CHANGES_REQUESTED" }),
  pr({ number: 3, repo: "acme/web" }),
];

function respond(viewer: string | null) {
  vi.mocked(api.listPulls).mockResolvedValue({
    items: ITEMS,
    viewer_login: viewer,
    synced_at: null,
    stale_repos: [],
    pending: false,
  });
}

function mount(path = "/ws/pulls", push = vi.fn(), replace = vi.fn()) {
  const url = new URL(path, "https://example.test");
  const adapter: NavigationAdapter = {
    pathname: url.pathname,
    searchParams: url.searchParams,
    hash: "",
    push,
    replace,
    back: vi.fn(),
    getShareableUrl: (p) => p,
  };
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return renderWithI18n(
    <QueryClientProvider client={client}>
      <NavigationProvider value={adapter}>
        <PullsPanel />
      </NavigationProvider>
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  member.role = "member";
  respond("octocat");
  vi.mocked(api.listPullsViews).mockReset().mockResolvedValue([]);
  vi.mocked(api.listPullsHiddenRepos).mockReset().mockResolvedValue([]);
  vi.mocked(api.setPullsHiddenRepos).mockReset().mockResolvedValue([]);
});

describe("PullsPanel", () => {
  it("renders views with counts", async () => {
    mount();
    const needs = await screen.findByRole("link", { name: /^Needs you/ });
    expect(await within(needs).findByText("2")).toBeInTheDocument();
    expect(needs).toHaveAttribute("aria-current", "page");
    expect(screen.getByRole("link", { name: /^Review requested/ })).toHaveAttribute(
      "href",
      "/ws/pulls?view=review",
    );
    expect(screen.getByRole("link", { name: /^Insights/ })).toBeInTheDocument();
    expect(screen.getByRole("link", { name: /^Opened by agents/ })).toBeInTheDocument();
  });

  it("selecting a repo sets the repo param", async () => {
    const push = vi.fn();
    mount("/ws/pulls", push);
    const repo = await screen.findByRole("link", { name: /^acme\/api/ });
    expect(within(repo).getByText("2")).toBeInTheDocument();
    fireEvent.click(repo);
    expect(push).toHaveBeenCalledWith("/ws/pulls?repo=acme%2Fapi");
  });

  it("clears the repo when the active repo is clicked again", async () => {
    const push = vi.fn();
    mount("/ws/pulls?repo=acme/api", push);
    const repo = await screen.findByRole("link", { name: /^acme\/api/ });
    expect(repo).toHaveAttribute("aria-current", "page");
    fireEvent.click(repo);
    expect(push).toHaveBeenCalledWith("/ws/pulls");
  });

  it("shows connect prompt without github login", async () => {
    respond(null);
    mount();
    const connect = await screen.findByRole("link", { name: /Connect GitHub/ });
    expect(connect).toHaveAttribute("href", "/ws/settings?tab=profile");
    const needs = screen.getByRole("link", { name: /^Needs you/ });
    expect(within(needs).queryByText(/^\d+$/)).toBeNull();
  });

  it("hide repo is admin-only", async () => {
    mount();
    await screen.findByRole("link", { name: /^acme\/api/ });
    expect(screen.queryByRole("button", { name: /Actions for acme\/api/ })).toBeNull();
    expect(screen.queryByText(/Hidden repos/)).toBeNull();
    expect(api.listPullsHiddenRepos).not.toHaveBeenCalled();
  });

  it("saves the current filters as a named view", async () => {
    vi.mocked(api.createPullsView).mockResolvedValue({
      id: "v1",
      name: "API reviews",
      filters: {},
      position: 0,
      created_by: "u1",
    });
    mount("/ws/pulls?repo=acme/api&status=ci_failing&group=repo");
    await screen.findByRole("link", { name: /^acme\/api/ });
    fireEvent.click(screen.getByRole("button", { name: "Save current filters as a view" }));
    const input = screen.getByRole("textbox");
    fireEvent.change(input, { target: { value: "API reviews" } });
    fireEvent.keyDown(input, { key: "Enter" });
    await vi.waitFor(() =>
      expect(api.createPullsView).toHaveBeenCalledWith({
        name: "API reviews",
        filters: { group: "repo", repo: "acme/api", status: "ci_failing" },
      }),
    );
  });

  it("an admin hides a repo and unhides a hidden one", async () => {
    member.role = "admin";
    vi.mocked(api.listPullsHiddenRepos).mockResolvedValue(["acme/old"]);
    mount();
    await screen.findByRole("link", { name: /^acme\/api/ });

    fireEvent.pointerDown(screen.getByRole("button", { name: "Actions for acme/api" }), { button: 0 });
    fireEvent.click(screen.getByRole("button", { name: "Actions for acme/api" }));
    fireEvent.click(await screen.findByRole("menuitem", { name: "Hide repo for everyone" }));
    await vi.waitFor(() =>
      expect(api.setPullsHiddenRepos).toHaveBeenCalledWith(["acme/old", "acme/api"]),
    );

    fireEvent.click(await screen.findByRole("button", { name: /Hidden repos \(1\)/ }));
    fireEvent.click(await screen.findByRole("button", { name: "Unhide acme/old" }));
    await vi.waitFor(() => expect(api.setPullsHiddenRepos).toHaveBeenLastCalledWith([]));
  });
});
