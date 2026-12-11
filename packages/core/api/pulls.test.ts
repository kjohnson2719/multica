// @vitest-environment node
import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiClient } from "./client";

afterEach(() => vi.unstubAllGlobals());

const client = (body: unknown, status = 200) => {
  const fetchMock = vi.fn().mockResolvedValue(Response.json(body, { status }));
  vi.stubGlobal("fetch", fetchMock);
  return { api: new ApiClient("https://api.example.test"), fetchMock };
};

const pull = (over: Record<string, unknown> = {}) => ({
  repo: "acme/api",
  number: 7,
  title: "Add retries",
  url: "https://github.com/acme/api/pull/7",
  state: "open",
  draft: false,
  author: "octocat",
  author_type: "User",
  agent_name: null,
  head: "retries",
  head_sha: "abc123",
  base: "main",
  created_at: "2026-01-01T00:00:00Z",
  updated_at: "2026-01-02T00:00:00Z",
  review_decision: null,
  check_status: "SUCCESS",
  mergeable: "MERGEABLE",
  additions: 3,
  deletions: 1,
  changed_files: 2,
  review_requests: [{ login: "hubot" }],
  reviews: [],
  linked_issues: [],
  repo_in_workspace: true,
  ...over,
});

describe("listPulls", () => {
  it("parses a well-formed payload", async () => {
    const { api } = client({
      items: [pull()],
      viewer_login: "octocat",
      synced_at: "2026-01-02T00:00:00Z",
      stale_repos: ["acme/web"],
      pending: true,
    });
    const res = await api.listPulls();
    expect(res.items).toHaveLength(1);
    expect(res.items[0]?.repo).toBe("acme/api");
    expect(res.viewer_login).toBe("octocat");
    expect(res.stale_repos).toEqual(["acme/web"]);
    expect(res.pending).toBe(true);
  });

  it("falls back on malformed payload", async () => {
    const { api } = client({ items: "nope" });
    await expect(api.listPulls()).resolves.toMatchObject({ items: [] });
  });

  it("keeps unknown check_status values", async () => {
    const { api } = client({ items: [pull({ check_status: "SOMETHING_NEW", state: "weird" })] });
    const res = await api.listPulls();
    expect(res.items[0]?.check_status).toBe("SOMETHING_NEW");
    expect(res.items[0]?.state).toBe("weird");
  });

  it("drops a malformed row but keeps the rest", async () => {
    const { api } = client({ items: [pull(), { nonsense: true }] });
    const res = await api.listPulls();
    expect(res.items).toHaveLength(1);
  });
});

describe("getPullsInsights", () => {
  it("tolerates null medians", async () => {
    const { api, fetchMock } = client({
      weeks: [{ week_start: "2026-01-05T00:00:00Z", opened: 2, merged: 1, median_first_review_hours: null }],
      headline: {
        open: 4, drafts: 1, open_over_week: 2,
        median_first_review_hours: null, prev_median_first_review_hours: null,
        merged_this_week: 1, merged_last_week: 0,
      },
    });
    const res = await api.getPullsInsights("acme/api");
    expect(res.weeks[0]?.median_first_review_hours).toBeNull();
    expect(res.headline.median_first_review_hours).toBeNull();
    expect(String(fetchMock.mock.calls[0]?.[0])).toContain("/api/pull-requests/insights?repo=acme%2Fapi");
  });

  it("falls back on a malformed payload", async () => {
    const { api } = client(null);
    const res = await api.getPullsInsights();
    expect(res.weeks).toEqual([]);
    expect(res.headline.open).toBe(0);
  });
});

describe("hidden repos and views", () => {
  it("returns the hidden repos list and tolerates garbage", async () => {
    expect(await client({ repos: ["acme/api"] }).api.listPullsHiddenRepos()).toEqual(["acme/api"]);
    expect(await client({ repos: 5 }).api.listPullsHiddenRepos()).toEqual([]);
  });

  it("unwraps views and drops malformed rows", async () => {
    const { api } = client({
      views: [{ id: "v1", name: "Mine", filters: { author: "octocat" }, position: 0, created_by: "u1" }, { id: 3 }],
    });
    const views = await api.listPullsViews();
    expect(views).toHaveLength(1);
    expect(views[0]?.filters).toEqual({ author: "octocat" });
  });
});

describe("pull actions", () => {
  it("encodes repo segments and sends the issue id", async () => {
    const { api, fetchMock } = client({ issue_id: "i1", pull_request_id: "p1" });
    await api.linkPullIssue("acme/api", 7, "i1");
    const [url, init] = fetchMock.mock.calls[0] ?? [];
    expect(String(url)).toContain("/api/pull-requests/acme/api/7/issues");
    expect(init?.method).toBe("POST");
    expect(JSON.parse(String(init?.body))).toEqual({ issue_id: "i1" });
  });

  it("refreshPulls resolves on 202", async () => {
    const { api } = client({ pending: true }, 202);
    await expect(api.refreshPulls()).resolves.toBeUndefined();
  });

  it("handOffPull rejects a malformed response instead of returning a fake issue", async () => {
    const { api, fetchMock } = client({ issue: "nope" }, 201);
    await expect(api.handOffPull("acme/api", 7, "fix_checks", "a1")).rejects.toThrow("malformed");
    const [url, init] = fetchMock.mock.calls[0] ?? [];
    expect(String(url)).toContain("/api/pull-requests/acme/api/7/handoff");
    expect(JSON.parse(String(init?.body))).toEqual({ kind: "fix_checks", agent_id: "a1" });
  });
});
