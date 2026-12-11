"use client";

import { useCallback, useMemo } from "react";
import { useWorkspacePaths } from "@multica/core/paths";
import { useNavigation } from "../navigation";

export interface PullsUrlState {
  /** needs | mine | review | everyone | insights | a built-in view key | a saved view id. */
  view: string;
  repo: string | null;
  author: string | null;
  status: string | null;
  issue: "linked" | "unlinked" | null;
  q: string;
  group: "status" | "repo" | "none";
}

const DEFAULT_VIEW = "needs";
const DEFAULT_GROUP = "status";

function parse(params: URLSearchParams): PullsUrlState {
  const issue = params.get("issue");
  const group = params.get("group");
  return {
    view: params.get("view") || DEFAULT_VIEW,
    repo: params.get("repo") || null,
    author: params.get("author") || null,
    status: params.get("status") || null,
    issue: issue === "linked" || issue === "unlinked" ? issue : null,
    q: params.get("q") ?? "",
    group: group === "repo" || group === "none" ? group : DEFAULT_GROUP,
  };
}

/** What a view switch resets the filters to; the repo scope is kept. */
const VIEW_DEFAULTS: Omit<PullsUrlState, "view" | "repo"> = {
  author: null,
  status: null,
  issue: null,
  q: "",
  group: DEFAULT_GROUP,
};

const OWNED = ["view", "repo", "author", "status", "issue", "q", "group"];

/** Writes the owned params over `base`, leaving every other param as it was. */
function serialize(state: PullsUrlState, base: URLSearchParams): string {
  const params = new URLSearchParams(base);
  for (const key of OWNED) params.delete(key);
  if (state.view !== DEFAULT_VIEW) params.set("view", state.view);
  if (state.repo) params.set("repo", state.repo);
  if (state.author) params.set("author", state.author);
  if (state.status) params.set("status", state.status);
  if (state.issue) params.set("issue", state.issue);
  if (state.q) params.set("q", state.q);
  if (state.group !== DEFAULT_GROUP) params.set("group", state.group);
  return params.toString();
}

/**
 * The hub's view state lives in the URL, so it is per tab and bookmarkable.
 * Defaults are omitted from links. Switching view (to or from a saved view
 * included) keeps the repo scope but resets every other filter (author,
 * status, issue, search, grouping) unless the patch sets it, and closes the
 * selected PR (`pr`). Params the hub does not own are preserved.
 */
export function usePullsUrlState() {
  const { searchParams, replace } = useNavigation();
  const base = useWorkspacePaths().pulls();
  const state = useMemo(() => parse(searchParams), [searchParams]);

  const hrefFor = useCallback(
    (patch: Partial<PullsUrlState>): string => {
      const switching = patch.view !== undefined && patch.view !== state.view;
      const next: PullsUrlState = switching
        ? { ...VIEW_DEFAULTS, view: state.view, repo: state.repo, ...patch }
        : { ...state, ...patch };
      const kept = new URLSearchParams(searchParams);
      if (switching) kept.delete("pr");
      const query = serialize(next, kept);
      return query ? `${base}?${query}` : base;
    },
    [state, base, searchParams],
  );

  const set = useCallback(
    (patch: Partial<PullsUrlState>) => replace(hrefFor(patch)),
    [hrefFor, replace],
  );

  return { state, set, hrefFor };
}

/**
 * The PR open in the detail pane, as `pr=<owner/repo#n>`. It lives beside the
 * hub's view params rather than among them: view filters never write it, and
 * a view switch drops it (see usePullsUrlState).
 */
export function usePullsSelectedPr(): [string | null, (key: string | null) => void] {
  const { searchParams, replace } = useNavigation();
  const base = useWorkspacePaths().pulls();
  const selected = searchParams.get("pr") || null;
  const select = useCallback(
    (key: string | null) => {
      const params = new URLSearchParams(searchParams);
      if (key) params.set("pr", key);
      else params.delete("pr");
      const query = params.toString();
      replace(query ? `${base}?${query}` : base);
    },
    [searchParams, base, replace],
  );
  return [selected, select];
}
