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

function serialize(state: PullsUrlState): string {
  const params = new URLSearchParams();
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
 * Defaults are omitted from links. Switching view keeps the repo scope but
 * drops the status filter, unless the patch sets it.
 */
export function usePullsUrlState() {
  const { searchParams, replace } = useNavigation();
  const base = useWorkspacePaths().pulls();
  const state = useMemo(() => parse(searchParams), [searchParams]);

  const hrefFor = useCallback(
    (patch: Partial<PullsUrlState>): string => {
      const next: PullsUrlState = { ...state, ...patch };
      if (patch.view !== undefined && patch.view !== state.view && !("status" in patch)) {
        next.status = null;
      }
      const query = serialize(next);
      return query ? `${base}?${query}` : base;
    },
    [state, base],
  );

  const set = useCallback(
    (patch: Partial<PullsUrlState>) => replace(hrefFor(patch)),
    [hrefFor, replace],
  );

  return { state, set, hrefFor };
}
