// Pure view logic for the PR hub: which PRs a view and its filters keep, and the counts behind the
// summary band and insights. Every function takes `now` as a millisecond epoch number (Date.now()),
// never reading the clock itself, so results are deterministic.

import type { PullItem } from "../types/pulls";

export type NeedsReason =
  | "review_requested"
  | "changes_requested"
  | "conflicts"
  | "checks_failing"
  | "ready_to_merge";

export type PullGroup =
  | "needs_work"
  | "ready_to_merge"
  | "in_review"
  | "approved"
  | "drafts";

export const GROUP_ORDER: readonly PullGroup[] = [
  "needs_work",
  "ready_to_merge",
  "in_review",
  "approved",
  "drafts",
];

export const STATUSES = [
  "changes",
  "awaiting",
  "approved",
  "ready",
  "ci_failing",
  "conflicts",
  "draft",
] as const;
export type PullStatus = (typeof STATUSES)[number];

/** Main views plus the three built-in saved views. */
export const BUILTIN_VIEWS = [
  "needs",
  "mine",
  "review",
  "everyone",
  "agents",
  "unlinked",
  "quiet",
] as const;
export type PullView = (typeof BUILTIN_VIEWS)[number];

export interface PullFilters {
  author?: string | null;
  status?: string | null;
  issue?: "linked" | "unlinked" | null;
}

const DAY_MS = 86_400_000;
const QUIET_DAYS = 3;

const same = (a: string | null | undefined, b: string) =>
  a != null && a.toLowerCase() === b.toLowerCase();

const timeOf = (iso: string | null): number | null => {
  if (!iso) return null;
  const t = Date.parse(iso);
  return Number.isNaN(t) ? null : t;
};

export const conflicted = (pr: PullItem) => pr.mergeable === "CONFLICTING";
export const failing = (pr: PullItem) =>
  pr.check_status === "FAILURE" || pr.check_status === "ERROR";

/** Approved, green, not a draft and free of conflicts. */
export const isReady = (pr: PullItem) =>
  !pr.draft &&
  pr.review_decision === "APPROVED" &&
  pr.check_status === "SUCCESS" &&
  !conflicted(pr);

const requestedOf = (pr: PullItem, login: string) =>
  pr.review_requests.some((r) => same(r.login, login));

/** Why a PR is waiting on the viewer, or null. Drafts and team requests never count. */
export function needsYou(pr: PullItem, viewer: string | null): NeedsReason | null {
  if (!viewer || pr.draft) return null;
  if (requestedOf(pr, viewer)) return "review_requested";
  if (!same(pr.author, viewer)) return null;
  if (pr.review_decision === "CHANGES_REQUESTED") return "changes_requested";
  if (conflicted(pr)) return "conflicts";
  if (failing(pr)) return "checks_failing";
  if (isReady(pr)) return "ready_to_merge";
  return null;
}

export function inView(
  pr: PullItem,
  view: string,
  viewer: string | null,
  now: number,
): boolean {
  switch (view) {
    case "everyone":
      return true;
    case "needs":
      return needsYou(pr, viewer) !== null;
    case "mine":
      return !!viewer && same(pr.author, viewer);
    case "review":
      return !!viewer && requestedOf(pr, viewer);
    case "agents":
      return pr.agent_name !== null;
    case "unlinked":
      return pr.linked_issues.length === 0;
    case "quiet": {
      const updated = timeOf(pr.updated_at);
      return updated !== null && now - updated >= QUIET_DAYS * DAY_MS;
    }
    default:
      return false;
  }
}

export function statusGroup(pr: PullItem): PullGroup {
  if (pr.draft) return "drafts";
  if (pr.review_decision === "CHANGES_REQUESTED" || failing(pr) || conflicted(pr)) {
    return "needs_work";
  }
  if (isReady(pr)) return "ready_to_merge";
  if (pr.review_decision === "APPROVED") return "approved";
  return "in_review";
}

export function hasStatus(pr: PullItem, status: PullStatus): boolean {
  switch (status) {
    case "draft":
      return pr.draft;
    case "ci_failing":
      return failing(pr);
    case "conflicts":
      return conflicted(pr);
    case "ready":
      return isReady(pr);
    case "changes":
      return !pr.draft && pr.review_decision === "CHANGES_REQUESTED";
    case "approved":
      return !pr.draft && pr.review_decision === "APPROVED";
    case "awaiting":
      return (
        !pr.draft &&
        pr.review_decision !== "CHANGES_REQUESTED" &&
        pr.review_decision !== "APPROVED"
      );
  }
}

/** Lower sorts first: how urgently a PR needs attention. */
export function attentionRank(pr: PullItem): number {
  if (pr.draft) return 4;
  if (pr.review_decision === "CHANGES_REQUESTED") return 0;
  if (failing(pr) || conflicted(pr)) return 1;
  if (pr.review_decision === "REVIEW_REQUIRED" || pr.review_requests.length > 0) return 2;
  return 3;
}

function matchesStatus(pr: PullItem, status: string): boolean {
  if (status.startsWith("group:")) return statusGroup(pr) === status.slice("group:".length);
  if ((STATUSES as readonly string[]).includes(status)) {
    return hasStatus(pr, status as PullStatus);
  }
  return true; // unknown status values filter nothing
}

/**
 * Filters and free text. Author `@agents` means any agent-opened PR; status is a STATUSES value
 * or `group:<groupId>`. The query is case-insensitive over title, head, repo, `#number` and
 * linked issue identifiers.
 */
export function matches(pr: PullItem, filters: PullFilters, query: string): boolean {
  const { author, status, issue } = filters;
  if (author) {
    if (author === "@agents") {
      if (pr.agent_name === null) return false;
    } else if (!same(pr.author, author)) return false;
  }
  if (status && !matchesStatus(pr, status)) return false;
  if (issue === "linked" && pr.linked_issues.length === 0) return false;
  if (issue === "unlinked" && pr.linked_issues.length > 0) return false;
  const text = query.trim().toLowerCase();
  if (!text) return true;
  return [
    pr.title,
    pr.head ?? "",
    pr.repo,
    "#" + pr.number,
    ...pr.linked_issues.map((i) => i.identifier),
  ].some((field) => field.toLowerCase().includes(text));
}

const AGE_EDGES_DAYS = [1, 3, 7, 28];

/** Counts of PRs aged <1d, 1-3d, 3-7d, 1-4w and >4w by creation time. PRs without created_at are skipped. */
export function ageBuckets(prs: PullItem[], now: number): number[] {
  const counts = [0, 0, 0, 0, 0];
  for (const pr of prs) {
    const created = timeOf(pr.created_at);
    if (created === null) continue;
    const days = (now - created) / DAY_MS;
    const index = AGE_EDGES_DAYS.findIndex((edge) => days < edge);
    const bucket = index === -1 ? AGE_EDGES_DAYS.length : index;
    counts[bucket] = (counts[bucket] ?? 0) + 1;
  }
  return counts;
}

function median(values: number[]): number | null {
  if (values.length === 0) return null;
  const sorted = [...values].sort((a, b) => a - b);
  const mid = sorted.length >> 1;
  return sorted.length % 2 ? sorted[mid]! : (sorted[mid - 1]! + sorted[mid]!) / 2;
}

export interface BandStats {
  byGroup: Record<PullGroup, number>;
  medianAgeMs: number | null;
  oldest: PullItem | null;
  noReviewAfterDay: number;
}

export function bandStats(prs: PullItem[], now: number): BandStats {
  const byGroup: Record<PullGroup, number> = {
    needs_work: 0,
    ready_to_merge: 0,
    in_review: 0,
    approved: 0,
    drafts: 0,
  };
  const ages: number[] = [];
  let oldest: PullItem | null = null;
  let oldestAt = Infinity;
  let noReviewAfterDay = 0;
  for (const pr of prs) {
    byGroup[statusGroup(pr)]++;
    const created = timeOf(pr.created_at);
    if (created === null) continue;
    ages.push(now - created);
    if (created < oldestAt) {
      oldestAt = created;
      oldest = pr;
    }
    if (!pr.draft && pr.reviews.length === 0 && now - created > DAY_MS) noReviewAfterDay++;
  }
  return { byGroup, medianAgeMs: median(ages), oldest, noReviewAfterDay };
}

function tally(names: string[]) {
  const counts = new Map<string, number>();
  for (const name of names) counts.set(name, (counts.get(name) ?? 0) + 1);
  return [...counts]
    .map(([name, count]) => ({ name, count }))
    .sort(
      (a, b) =>
        b.count - a.count ||
        a.name.localeCompare(b.name, undefined, { sensitivity: "base" }),
    );
}

/** PRs per author: the top ones, then one "N others" row (unknown authors count as others). */
export function byAuthor(
  prs: PullItem[],
  top = 6,
): { name: string; count: number; others?: boolean }[] {
  const counts = tally(prs.flatMap((pr) => (pr.author ? [pr.author] : [])));
  const shown = counts.slice(0, top);
  const rest = prs.length - shown.reduce((sum, { count }) => sum + count, 0);
  return [...shown, ...(rest ? [{ name: rest + " others", count: rest, others: true }] : [])];
}

/** Pending review requests per reviewer login, most first. A reviewer who already reviewed a PR does not count for it. */
export function reviewLoad(prs: PullItem[], top = 6): { name: string; count: number }[] {
  const pending = prs.flatMap((pr) => {
    const reviewed = new Set(pr.reviews.map((r) => r.login.toLowerCase()));
    return pr.review_requests.flatMap((r) =>
      r.login && !reviewed.has(r.login.toLowerCase()) ? [r.login] : [],
    );
  });
  return tally(pending).slice(0, top);
}
