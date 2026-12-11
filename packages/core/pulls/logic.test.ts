// @vitest-environment node
import { describe, expect, it } from "vitest";
import type { PullItem } from "../types/pulls";
import {
  BUILTIN_VIEWS,
  GROUP_ORDER,
  STATUSES,
  ageBuckets,
  attentionRank,
  bandStats,
  byAuthor,
  hasStatus,
  inView,
  isReady,
  matches,
  needsYou,
  reviewLoad,
  statusGroup,
} from "./logic";

const NOW = Date.parse("2026-03-10T12:00:00Z");
const H = 3_600_000;
const D = 24 * H;
const ago = (ms: number) => new Date(NOW - ms).toISOString();

function pr(over: Partial<PullItem> = {}): PullItem {
  return {
    repo: "acme/api",
    number: 1,
    title: "Add widget",
    url: "https://github.com/acme/api/pull/1",
    state: "open",
    draft: false,
    author: "octocat",
    author_type: "User",
    agent_name: null,
    head: "feat/widget",
    head_sha: null,
    base: "main",
    created_at: ago(2 * H),
    updated_at: ago(H),
    review_decision: "REVIEW_REQUIRED",
    check_status: "PENDING",
    mergeable: "MERGEABLE",
    additions: 1,
    deletions: 1,
    changed_files: 1,
    review_requests: [],
    reviews: [],
    linked_issues: [],
    repo_in_workspace: true,
    ...over,
  };
}

describe("needsYou", () => {
  it("review_requested for a login request, case-insensitively", () => {
    const p = pr({ author: "hubot", review_requests: [{ login: "OctoCat" }] });
    expect(needsYou(p, "octocat")).toBe("review_requested");
  });
  it("ignores team requests", () => {
    expect(needsYou(pr({ author: "hubot", review_requests: [{ team: "octocat" }] }), "octocat")).toBeNull();
  });
  it("changes_requested on own PR", () => {
    expect(needsYou(pr({ review_decision: "CHANGES_REQUESTED" }), "octocat")).toBe("changes_requested");
  });
  it("conflicts on own PR", () => {
    expect(needsYou(pr({ mergeable: "CONFLICTING" }), "octocat")).toBe("conflicts");
  });
  it("checks_failing on own PR", () => {
    expect(needsYou(pr({ check_status: "ERROR" }), "octocat")).toBe("checks_failing");
  });
  it("ready_to_merge last", () => {
    const ready = pr({ review_decision: "APPROVED", check_status: "SUCCESS" });
    expect(needsYou(ready, "octocat")).toBe("ready_to_merge");
    expect(needsYou({ ...ready, mergeable: "CONFLICTING" }, "octocat")).toBe("conflicts");
  });
  it("is null for drafts, other people's PRs and a null viewer", () => {
    expect(needsYou(pr({ draft: true, review_decision: "CHANGES_REQUESTED" }), "octocat")).toBeNull();
    expect(needsYou(pr({ author: "hubot", review_decision: "CHANGES_REQUESTED" }), "octocat")).toBeNull();
    expect(needsYou(pr({ review_decision: "CHANGES_REQUESTED" }), null)).toBeNull();
  });
});

describe("isReady", () => {
  it("needs approval, green checks, no draft and no conflicts", () => {
    const base = pr({ review_decision: "APPROVED", check_status: "SUCCESS" });
    expect(isReady(base)).toBe(true);
    expect(isReady({ ...base, draft: true })).toBe(false);
    expect(isReady({ ...base, check_status: "PENDING" })).toBe(false);
    expect(isReady({ ...base, mergeable: "CONFLICTING" })).toBe(false);
    expect(isReady({ ...base, mergeable: "UNKNOWN" })).toBe(true);
  });
});

describe("inView", () => {
  it("lists every built-in view key", () => {
    expect([...BUILTIN_VIEWS]).toEqual(["needs", "mine", "review", "everyone", "agents", "unlinked", "quiet"]);
  });
  it("quiet counts exactly 3 days", () => {
    expect(inView(pr({ updated_at: ago(3 * D) }), "quiet", null, NOW)).toBe(true);
    expect(inView(pr({ updated_at: ago(3 * D - 1) }), "quiet", null, NOW)).toBe(false);
  });
  it("mine, review, needs and a null viewer", () => {
    const p = pr({ review_requests: [{ login: "hubot" }] });
    expect(inView(p, "mine", "OCTOCAT", NOW)).toBe(true);
    expect(inView(p, "review", "hubot", NOW)).toBe(true);
    expect(inView(p, "review", "octocat", NOW)).toBe(false);
    expect(inView(p, "needs", "hubot", NOW)).toBe(true);
    for (const v of ["mine", "review", "needs"]) expect(inView(p, v, null, NOW)).toBe(false);
  });
  it("everyone, agents, unlinked and unknown keys", () => {
    expect(inView(pr(), "everyone", null, NOW)).toBe(true);
    expect(inView(pr({ agent_name: "" }), "agents", null, NOW)).toBe(true);
    expect(inView(pr(), "agents", null, NOW)).toBe(false);
    expect(inView(pr(), "unlinked", null, NOW)).toBe(true);
    const linked = pr({ linked_issues: [{ id: "i", identifier: "ENG-1", title: "t", status: "todo" }] });
    expect(inView(linked, "unlinked", null, NOW)).toBe(false);
    expect(inView(pr(), "nope", "octocat", NOW)).toBe(false);
  });
});

describe("statusGroup", () => {
  it("assigns each group", () => {
    expect(statusGroup(pr({ draft: true }))).toBe("drafts");
    expect(statusGroup(pr({ review_decision: "CHANGES_REQUESTED" }))).toBe("needs_work");
    expect(statusGroup(pr({ check_status: "FAILURE" }))).toBe("needs_work");
    expect(statusGroup(pr({ mergeable: "CONFLICTING" }))).toBe("needs_work");
    expect(statusGroup(pr({ review_decision: "APPROVED", check_status: "SUCCESS" }))).toBe("ready_to_merge");
    expect(statusGroup(pr({ review_decision: "APPROVED", check_status: "PENDING" }))).toBe("approved");
    expect(statusGroup(pr())).toBe("in_review");
  });
  it("orders groups", () => {
    expect([...GROUP_ORDER]).toEqual(["needs_work", "ready_to_merge", "in_review", "approved", "drafts"]);
  });
});

describe("hasStatus", () => {
  it("evaluates every status", () => {
    const approved = pr({ review_decision: "APPROVED", check_status: "SUCCESS" });
    expect(STATUSES.filter((s) => hasStatus(approved, s))).toEqual(["approved", "ready"]);
    expect(STATUSES.filter((s) => hasStatus(pr(), s))).toEqual(["awaiting"]);
    expect(STATUSES.filter((s) => hasStatus(pr({ draft: true, check_status: "FAILURE" }), s))).toEqual([
      "ci_failing",
      "draft",
    ]);
    expect(hasStatus(pr({ review_decision: "CHANGES_REQUESTED", mergeable: "CONFLICTING" }), "changes")).toBe(true);
    expect(hasStatus(pr({ mergeable: "CONFLICTING" }), "conflicts")).toBe(true);
  });
});

describe("attentionRank", () => {
  it("orders changes, failing, awaiting, approved, draft", () => {
    const ranked = [
      pr({ number: 5, draft: true }),
      pr({ number: 4, review_decision: "APPROVED" }),
      pr({ number: 3 }),
      pr({ number: 2, check_status: "FAILURE" }),
      pr({ number: 1, review_decision: "CHANGES_REQUESTED" }),
    ].sort((a, b) => attentionRank(a) - attentionRank(b));
    expect(ranked.map((p) => p.number)).toEqual([1, 2, 3, 4, 5]);
  });
});

describe("matches", () => {
  const linked = pr({
    number: 42,
    linked_issues: [{ id: "i", identifier: "ENG-7", title: "t", status: "todo" }],
  });
  it("searches title, head, repo, number and issue identifiers", () => {
    for (const q of ["WIDGET", "feat/wid", "acme/api", "#42", "eng-7"]) expect(matches(linked, {}, q)).toBe(true);
    expect(matches(linked, {}, "zzz")).toBe(false);
    expect(matches(linked, {}, "  ")).toBe(true);
  });
  it("filters by author, @agents, status, group and issue", () => {
    expect(matches(linked, { author: "OCTOCAT" }, "")).toBe(true);
    expect(matches(linked, { author: "hubot" }, "")).toBe(false);
    expect(matches(linked, { author: "@agents" }, "")).toBe(false);
    expect(matches(pr({ agent_name: "bot-1" }), { author: "@agents" }, "")).toBe(true);
    expect(matches(linked, { status: "awaiting" }, "")).toBe(true);
    expect(matches(linked, { status: "draft" }, "")).toBe(false);
    expect(matches(linked, { status: "group:in_review" }, "")).toBe(true);
    expect(matches(linked, { status: "group:drafts" }, "")).toBe(false);
    expect(matches(linked, { issue: "linked" }, "")).toBe(true);
    expect(matches(linked, { issue: "unlinked" }, "")).toBe(false);
    expect(matches(pr(), { issue: "linked" }, "")).toBe(false);
  });
});

describe("ageBuckets", () => {
  it("uses edges at 1, 3, 7 and 28 days", () => {
    const at = (ms: number) => pr({ created_at: ago(ms) });
    expect(ageBuckets([at(23 * H)], NOW)).toEqual([1, 0, 0, 0, 0]);
    expect(ageBuckets([at(D)], NOW)).toEqual([0, 1, 0, 0, 0]);
    expect(ageBuckets([at(7 * D)], NOW)).toEqual([0, 0, 0, 1, 0]);
    expect(ageBuckets([at(28 * D), pr({ created_at: null })], NOW)).toEqual([0, 0, 0, 0, 1]);
  });
});

describe("bandStats", () => {
  it("counts groups, median age and oldest", () => {
    const a = pr({ number: 1, created_at: ago(2 * D) });
    const b = pr({ number: 2, created_at: ago(4 * D), draft: true });
    const c = pr({ number: 3, created_at: ago(6 * D), review_decision: "APPROVED", check_status: "SUCCESS" });
    const s = bandStats([a, b, c], NOW);
    expect(s.byGroup).toEqual({ needs_work: 0, ready_to_merge: 1, in_review: 1, approved: 0, drafts: 1 });
    expect(s.medianAgeMs).toBe(4 * D);
    expect(s.oldest?.number).toBe(3);
  });
  it("noReviewAfterDay excludes drafts, reviewed and recent PRs", () => {
    const old = (over: Partial<PullItem>) => pr({ created_at: ago(2 * D), ...over });
    const s = bandStats(
      [
        old({ number: 1 }),
        old({ number: 2, draft: true }),
        old({ number: 3, reviews: [{ login: "hubot", state: "COMMENTED", submitted_at: ago(D) }] }),
        pr({ number: 4, created_at: ago(23 * H) }),
        pr({ number: 5, created_at: ago(D) }),
      ],
      NOW,
    );
    expect(s.noReviewAfterDay).toBe(1);
  });
  it("handles an empty list", () => {
    expect(bandStats([], NOW)).toMatchObject({ medianAgeMs: null, oldest: null, noReviewAfterDay: 0 });
  });
});

describe("byAuthor and reviewLoad", () => {
  it("rolls authors past top into others", () => {
    const prs = [
      pr({ author: "b" }),
      pr({ author: "b" }),
      pr({ author: "a" }),
      pr({ author: "c" }),
      pr({ author: null }),
    ];
    expect(byAuthor(prs, 2)).toEqual([
      { name: "b", count: 2 },
      { name: "a", count: 1 },
      { name: "2 others", count: 2, others: true },
    ]);
  });
  it("counts pending login requests only", () => {
    const prs = [
      pr({
        review_requests: [{ login: "hubot" }, { login: "Mona" }, { team: "core" }],
        reviews: [{ login: "mona", state: "APPROVED", submitted_at: ago(H) }],
      }),
      pr({ review_requests: [{ login: "hubot" }] }),
    ];
    expect(reviewLoad(prs)).toEqual([{ name: "hubot", count: 2 }]);
  });
});
