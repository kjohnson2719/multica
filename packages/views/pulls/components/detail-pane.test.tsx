import { beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { toast } from "sonner";
import { ApiError, api } from "@multica/core/api";
import type { Agent, PullItem } from "@multica/core/types";
import { renderWithI18n } from "../../test/i18n";
import { DetailPane } from "./detail-pane";

vi.mock("@multica/core/api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/api")>()),
  api: {
    createIssueFromPull: vi.fn(),
    handOffPull: vi.fn(),
    linkPullIssue: vi.fn(),
    listAgents: vi.fn(),
  },
}));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws" }));
vi.mock("@multica/core/paths", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/paths")>()),
  useWorkspacePaths: () => ({ issueDetail: (ref: string) => `/ws/issues/${ref}` }),
}));
vi.mock("@multica/core/permissions", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/permissions")>()),
  useCurrentMember: () => ({ userId: "u1", role: "member", member: null, isLoading: false }),
}));
const push = vi.hoisted(() => vi.fn());
vi.mock("../../navigation", () => ({
  useNavigation: () => ({ push }),
  AppLink: ({ href, children }: { href: string; children: React.ReactNode }) => (
    <a href={href}>{children}</a>
  ),
}));
vi.mock("../../common/actor-avatar", () => ({ ActorAvatar: () => null }));
vi.mock("sonner", () => ({
  toast: { success: vi.fn(), error: vi.fn(), warning: vi.fn() },
}));

const URL_1 = "https://github.com/acme/api/pull/5";

function pr(overrides: Partial<PullItem> = {}): PullItem {
  return {
    repo: "acme/api",
    number: 5,
    title: "Add rate limits",
    url: URL_1,
    state: "open",
    draft: false,
    author: "someone",
    author_type: "User",
    agent_name: null,
    head: "rate-limits",
    head_sha: null,
    base: "main",
    created_at: new Date(Date.now() - 2 * 86_400_000).toISOString(),
    updated_at: null,
    review_decision: null,
    check_status: null,
    mergeable: null,
    additions: 10,
    deletions: 2,
    changed_files: 3,
    review_requests: [],
    reviews: [],
    linked_issues: [],
    repo_in_workspace: true,
    ...overrides,
  };
}

const READY = { review_decision: "APPROVED", check_status: "SUCCESS", mergeable: "MERGEABLE" };

const agent = {
  id: "agent-1",
  name: "Builder",
  owner_id: "u1",
  runtime_id: "rt-1",
  archived_at: null,
  permission_mode: "private",
  invocation_targets: [],
} as unknown as Agent;

function mount(item: PullItem, viewer: string | null = "octocat") {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return renderWithI18n(
    <QueryClientProvider client={client}>
      <DetailPane pr={item} viewer={viewer} onClose={() => {}} />
    </QueryClientProvider>,
  );
}

let opened: string[] = [];

beforeEach(() => {
  vi.clearAllMocks();
  opened = [];
  vi.spyOn(window, "open").mockImplementation((url) => {
    opened.push(String(url));
    return {} as Window;
  });
  vi.mocked(api.listAgents).mockResolvedValue([agent]);
});

describe("DetailPane", () => {
  it("merge link only when ready", () => {
    const { unmount } = mount(pr({ review_decision: "APPROVED", check_status: "PENDING" }));
    expect(screen.queryByRole("button", { name: "Merge on GitHub" })).toBeNull();
    unmount();

    mount(pr(READY));
    fireEvent.click(screen.getByRole("button", { name: "Merge on GitHub" }));
    expect(opened).toEqual([`${URL_1}#partial-pull-merging`]);
  });

  it("ready link only for viewer drafts", () => {
    const { unmount } = mount(pr({ draft: true, author: "someone" }));
    expect(screen.queryByRole("button", { name: "Ready for review on GitHub" })).toBeNull();
    unmount();

    const second = mount(pr({ draft: false, author: "octocat" }));
    expect(screen.queryByRole("button", { name: "Ready for review on GitHub" })).toBeNull();
    second.unmount();

    // The viewer's login matches case-insensitively.
    mount(pr({ draft: true, author: "OctoCat" }));
    fireEvent.click(screen.getByRole("button", { name: "Ready for review on GitHub" }));
    expect(opened).toEqual([URL_1]);
  });

  it("handoff disabled when repo not in workspace", () => {
    mount(pr({ check_status: "FAILURE", repo_in_workspace: false }));
    const button = screen.getByRole("button", { name: "Fix failing checks" });
    expect(button).toHaveAttribute("aria-disabled", "true");
    expect(button).toHaveAccessibleDescription(
      "Add this repository to the workspace to hand pull requests to agents",
    );
    fireEvent.click(button);
    expect(screen.queryByPlaceholderText("Search agents")).toBeNull();
    expect(api.handOffPull).not.toHaveBeenCalled();
  });

  it("hides the hand-off for merged and closed PRs", () => {
    const { unmount } = mount(pr({ state: "merged", check_status: "FAILURE" }));
    expect(screen.queryByText("Hand to an agent")).toBeNull();
    unmount();
    mount(pr({ state: "closed" }));
    expect(screen.queryByText("Hand to an agent")).toBeNull();
  });

  it("handoff kind follows state", async () => {
    const { unmount } = mount(pr());
    expect(screen.getByRole("button", { name: "Ask for a first-pass review" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Fix failing checks" })).toBeNull();
    unmount();

    vi.mocked(api.handOffPull).mockResolvedValue({
      issue: { id: "issue-9", identifier: "ACME-9", title: "Fix failing checks" } as never,
      assigned_task_id: "task-1",
    });
    mount(pr({ check_status: "FAILURE", review_decision: "CHANGES_REQUESTED" }));
    expect(screen.getByRole("button", { name: "Address review comments" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Ask for a first-pass review" })).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Fix failing checks" }));
    fireEvent.click(await screen.findByRole("button", { name: /Builder/ }));
    await waitFor(() =>
      expect(api.handOffPull).toHaveBeenCalledWith("acme/api", 5, "fix_checks", "agent-1"),
    );
    await waitFor(() =>
      expect(toast.success).toHaveBeenCalledWith(
        "Handed to an agent as ACME-9",
        expect.objectContaining({ action: expect.objectContaining({ label: "View issue" }) }),
      ),
    );
    const options = vi.mocked(toast.success).mock.calls[0]![1] as unknown as {
      action: { onClick: () => void };
    };
    options.action.onClick();
    expect(push).toHaveBeenCalledWith("/ws/issues/ACME-9");
  });

  it("create issue calls mutation and toasts", async () => {
    vi.mocked(api.createIssueFromPull).mockResolvedValue({
      id: "issue-12",
      identifier: "ACME-12",
      title: "Add rate limits",
    } as never);
    mount(pr());
    fireEvent.click(screen.getByRole("button", { name: "Create issue from PR" }));
    await waitFor(() => expect(api.createIssueFromPull).toHaveBeenCalledWith("acme/api", 5));
    await waitFor(() =>
      expect(toast.success).toHaveBeenCalledWith(
        "Created ACME-12",
        expect.objectContaining({ action: expect.objectContaining({ label: "View issue" }) }),
      ),
    );
  });

  it("names the existing issue when the title is taken", async () => {
    vi.mocked(api.createIssueFromPull).mockRejectedValueOnce(
      new ApiError("conflict", 409, "Conflict", {
        code: "active_duplicate_issue",
        error: "duplicate",
        issue: { id: "issue-3", identifier: "ACME-3", title: "Add rate limits" },
      }),
    );
    mount(pr());
    fireEvent.click(screen.getByRole("button", { name: "Create issue from PR" }));
    await waitFor(() =>
      expect(toast.error).toHaveBeenCalledWith(
        "ACME-3 already has this title",
        expect.objectContaining({ action: expect.objectContaining({ label: "View issue" }) }),
      ),
    );

    vi.mocked(api.createIssueFromPull).mockRejectedValueOnce(
      new ApiError("conflict", 409, "Conflict", { code: "active_duplicate_issue" }),
    );
    fireEvent.click(screen.getByRole("button", { name: "Create issue from PR" }));
    await waitFor(() =>
      expect(toast.error).toHaveBeenLastCalledWith("An issue with this title already exists"),
    );
  });

  it("lists linked issues instead of the link actions", () => {
    mount(
      pr({
        linked_issues: [{ id: "issue-4", identifier: "ACME-4", title: "Rate limits", status: "todo" }],
      }),
    );
    const link = screen.getByRole("link", { name: /ACME-4/ });
    expect(link).toHaveAttribute("href", "/ws/issues/ACME-4");
    expect(screen.queryByRole("button", { name: "Create issue from PR" })).toBeNull();
  });

  it("links the checks rollup to the checks page", () => {
    mount(pr({ check_status: "FAILURE" }));
    fireEvent.click(screen.getByRole("button", { name: "Checks failing" }));
    expect(opened).toEqual([`${URL_1}/checks`]);
  });

  it("lists reviews and pending requests", () => {
    mount(
      pr({
        reviews: [{ login: "hubot", state: "APPROVED", submitted_at: new Date().toISOString() }],
        review_requests: [{ login: "monalisa" }, { team: "acme/core" }],
      }),
    );
    const section = screen.getByRole("region", { name: "Reviewers" });
    expect(within(section).getByText("hubot")).toBeInTheDocument();
    expect(within(section).getByText(/^Approved/)).toBeInTheDocument();
    expect(within(section).getByText("monalisa")).toBeInTheDocument();
    expect(within(section).getByText("acme/core")).toBeInTheDocument();
    fireEvent.click(within(section).getByRole("button", { name: "Request on GitHub" }));
    expect(opened).toEqual([URL_1]);
  });
});
