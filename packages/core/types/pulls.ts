import type { Issue } from "./issue";

// PR hub wire types. Enum-like fields (state, check_status, review_decision,
// mergeable) stay plain strings: a newer server may send values this client
// does not know, and they must pass through unchanged.

export interface PullLinkedIssue {
  id: string;
  identifier: string;
  title: string;
  status: string;
}

export interface PullReviewRequest {
  login?: string;
  team?: string;
}

export interface PullReview {
  login: string;
  state: string;
  submitted_at: string;
}

export interface PullItem {
  repo: string;
  number: number;
  title: string;
  url: string;
  /** open | merged | closed, or a value from a newer server. */
  state: string;
  draft: boolean;
  author: string | null;
  /** User | Bot, or null when unknown. */
  author_type: string | null;
  /** Null for a human PR, the agent's name for an agent PR, "" for an unmatched bot PR. */
  agent_name: string | null;
  head: string | null;
  head_sha: string | null;
  base: string | null;
  created_at: string | null;
  updated_at: string | null;
  review_decision: string | null;
  check_status: string | null;
  mergeable: string | null;
  additions: number;
  deletions: number;
  changed_files: number;
  review_requests: PullReviewRequest[];
  reviews: PullReview[];
  linked_issues: PullLinkedIssue[];
  repo_in_workspace: boolean;
}

export interface PullsListResponse {
  items: PullItem[];
  viewer_login: string | null;
  synced_at: string | null;
  stale_repos: string[];
  pending: boolean;
}

export interface PullsInsightsWeek {
  week_start: string;
  opened: number;
  merged: number;
  median_first_review_hours: number | null;
}

export interface PullsInsightsHeadline {
  open: number;
  drafts: number;
  open_over_week: number;
  median_first_review_hours: number | null;
  prev_median_first_review_hours: number | null;
  merged_this_week: number;
  merged_last_week: number;
}

export interface PullsInsights {
  weeks: PullsInsightsWeek[];
  headline: PullsInsightsHeadline;
}

/** Filter keys a saved view can store; all values are strings. */
export type PullsViewFilters = Partial<
  Record<"author" | "status" | "issue" | "q" | "repo" | "group", string>
>;

export interface PullsSavedView {
  id: string;
  name: string;
  filters: PullsViewFilters;
  position: number;
  created_by: string;
}

export interface CreatePullsViewInput {
  name: string;
  filters: PullsViewFilters;
}

export interface UpdatePullsViewInput {
  name?: string;
  filters?: PullsViewFilters;
  position?: number;
}

export type PullsHandoffKind =
  | "fix_checks"
  | "address_review"
  | "resolve_conflicts"
  | "first_review";

export interface LinkPullIssueResponse {
  issue_id: string;
  pull_request_id: string;
}

export interface HandOffPullResponse {
  issue: Issue;
  assigned_task_id: string | null;
}
