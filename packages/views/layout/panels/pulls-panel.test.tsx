import { beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, screen, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { api } from "@multica/core/api";
import { configStore } from "@multica/core/config";
import { PR_HUB_FLAG } from "@multica/core/feature-flags/keys";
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
    updatePullsView: vi.fn(),
    deletePullsView: vi.fn(),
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
const member = vi.hoisted(() => ({ role: "member" as string | null, loading: false }));
vi.mock("@multica/core/permissions", () => ({
  useCurrentMember: () => ({
    userId: "u1",
    role: member.loading ? null : member.role,
    member: null,
    isLoading: member.loading,
  }),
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

const OWN_VIEW = {
  id: "v-own",
  name: "My failing",
  filters: {
    repo: "acme/web",
    status: "ci_failing",
    author: "octocat",
    issue: "unlinked",
    q: "fix",
    group: "repo",
  },
  position: 0,
  created_by: "u1",
};
const OTHER_VIEW = { id: "v-other", name: "Team view", filters: {}, position: 1, created_by: "u2" };

function openMenu(name: string) {
  const trigger = screen.getByRole("button", { name });
  fireEvent.pointerDown(trigger, { button: 0 });
  fireEvent.click(trigger);
}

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
  member.loading = false;
  configStore.getState().setFeatureFlags({ [PR_HUB_FLAG]: true });
  vi.mocked(api.listPulls).mockClear();
  respond("octocat");
  vi.mocked(api.listPullsViews).mockReset().mockResolvedValue([]);
  vi.mocked(api.listPullsHiddenRepos).mockReset().mockResolvedValue([]);
  vi.mocked(api.setPullsHiddenRepos).mockReset().mockResolvedValue([]);
});

describe("PullsPanel", () => {
  it.each([
    ["the hub is off", () => configStore.getState().setFeatureFlags({ [PR_HUB_FLAG]: false })],
    ["the viewer is a guest", () => (member.role = "guest")],
    ["membership is still loading", () => (member.loading = true)],
  ])("shows only its header and fetches nothing when %s", async (_, setup) => {
    setup();
    mount();
    expect(screen.getByRole("heading", { name: "Pull requests" })).toBeInTheDocument();
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(api.listPulls).not.toHaveBeenCalled();
    expect(api.listPullsViews).not.toHaveBeenCalled();
    expect(screen.queryByRole("link", { name: /^Needs you/ })).toBeNull();
  });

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
    for (const name of [/^Mine/, /^Review requested/]) {
      expect(within(screen.getByRole("link", { name })).queryByText(/^\d+$/)).toBeNull();
    }
    expect(within(screen.getByRole("link", { name: /^Everyone/ })).getByText("3")).toBeInTheDocument();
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
    await screen.findByRole("button", { name: "Actions for acme/api" });

    openMenu("Actions for acme/api");
    fireEvent.click(await screen.findByRole("menuitem", { name: "Hide repo for everyone" }));
    await vi.waitFor(() =>
      expect(api.setPullsHiddenRepos).toHaveBeenCalledWith(["acme/old", "acme/api"]),
    );

    fireEvent.click(await screen.findByRole("button", { name: /Hidden repos \(1\)/ }));
    fireEvent.click(await screen.findByRole("button", { name: "Unhide acme/old" }));
    await vi.waitFor(() => expect(api.setPullsHiddenRepos).toHaveBeenLastCalledWith([]));
  });

  it("offers no Hide before the hidden list has loaded, and sends nothing", async () => {
    member.role = "admin";
    vi.mocked(api.listPullsHiddenRepos).mockReturnValue(new Promise(() => {}));
    mount();
    await screen.findByRole("link", { name: /^acme\/api/ });
    expect(screen.queryByRole("button", { name: /Actions for acme\/api/ })).toBeNull();
    expect(api.setPullsHiddenRepos).not.toHaveBeenCalled();
  });

  it("clears the repo param when the active repo is hidden", async () => {
    member.role = "admin";
    const replace = vi.fn();
    mount("/ws/pulls?repo=acme/api", vi.fn(), replace);
    await screen.findByRole("button", { name: "Actions for acme/api" });
    openMenu("Actions for acme/api");
    fireEvent.click(await screen.findByRole("menuitem", { name: "Hide repo for everyone" }));
    await vi.waitFor(() => expect(replace).toHaveBeenCalledWith("/ws/pulls"));
  });

  describe("saved views", () => {
    beforeEach(() => {
      vi.mocked(api.listPullsViews).mockResolvedValue([OWN_VIEW, OTHER_VIEW]);
      vi.mocked(api.updatePullsView).mockReset().mockResolvedValue(OTHER_VIEW);
      vi.mocked(api.deletePullsView).mockReset().mockResolvedValue(undefined);
    });

    it("applies the stored filters when a saved view is clicked", async () => {
      const push = vi.fn();
      mount("/ws/pulls?view=mine", push);
      const row = await screen.findByRole("link", { name: /^My failing/ });
      const expected =
        "/ws/pulls?view=v-own&repo=acme%2Fweb&author=octocat&status=ci_failing&issue=unlinked&q=fix&group=repo";
      expect(row).toHaveAttribute("href", expected);
      fireEvent.click(row);
      expect(push).toHaveBeenCalledWith(expected);
    });

    it("lets a member manage only their own views", async () => {
      mount();
      await screen.findByRole("link", { name: /^Team view/ });
      expect(screen.getByRole("button", { name: "Actions for My failing" })).toBeInTheDocument();
      expect(screen.queryByRole("button", { name: "Actions for Team view" })).toBeNull();
    });

    it("gives the built-in views no menu", async () => {
      member.role = "admin";
      mount();
      await screen.findByRole("link", { name: /^Opened by agents/ });
      await screen.findByRole("button", { name: "Actions for Team view" });
      for (const name of ["Opened by agents", "No linked issue", "Quiet for 3+ days"]) {
        expect(screen.queryByRole("button", { name: `Actions for ${name}` })).toBeNull();
      }
    });

    it("lets an admin rename and delete another member's view", async () => {
      member.role = "admin";
      mount();
      await screen.findByRole("button", { name: "Actions for Team view" });

      openMenu("Actions for Team view");
      fireEvent.click(await screen.findByRole("menuitem", { name: "Rename" }));
      const input = screen.getByRole("textbox");
      fireEvent.change(input, { target: { value: "Renamed" } });
      fireEvent.keyDown(input, { key: "Enter" });
      await vi.waitFor(() =>
        expect(api.updatePullsView).toHaveBeenCalledWith("v-other", { name: "Renamed" }),
      );

      await screen.findByRole("button", { name: "Actions for Team view" });
      openMenu("Actions for Team view");
      fireEvent.click(await screen.findByRole("menuitem", { name: "Delete" }));
      await vi.waitFor(() => expect(api.deletePullsView).toHaveBeenCalledWith("v-other"));
    });
  });

  describe("url params", () => {
    it("keeps params it does not own, and closes the selected PR on a view change only", async () => {
      mount("/ws/pulls?pr=acme%2Fapi%231&repo=acme%2Fapi");
      const web = await screen.findByRole("link", { name: /^acme\/web/ });
      expect(web).toHaveAttribute("href", "/ws/pulls?pr=acme%2Fapi%231&repo=acme%2Fweb");
      expect(screen.getByRole("link", { name: /^Mine/ })).toHaveAttribute(
        "href",
        "/ws/pulls?view=mine&repo=acme%2Fapi",
      );
    });

    it("leaving a saved view resets its filters but keeps the repo scope", async () => {
      vi.mocked(api.listPullsViews).mockResolvedValue([OWN_VIEW]);
      mount(
        "/ws/pulls?view=v-own&repo=acme%2Fweb&author=octocat&status=ci_failing&issue=unlinked&q=fix&group=repo&pr=acme%2Fweb%233",
      );
      const mine = await screen.findByRole("link", { name: /^Mine/ });
      expect(mine).toHaveAttribute("href", "/ws/pulls?view=mine&repo=acme%2Fweb");
      expect(screen.getByRole("link", { name: /^Opened by agents/ })).toHaveAttribute(
        "href",
        "/ws/pulls?view=agents&repo=acme%2Fweb",
      );
      // A filter change within the view keeps the other filters.
      expect(await screen.findByRole("link", { name: /^acme\/api/ })).toHaveAttribute(
        "href",
        "/ws/pulls?pr=acme%2Fweb%233&view=v-own&repo=acme%2Fapi&author=octocat&status=ci_failing&issue=unlinked&q=fix&group=repo",
      );
    });
  });
});
