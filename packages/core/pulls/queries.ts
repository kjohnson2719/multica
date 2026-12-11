import { queryOptions } from "@tanstack/react-query";
import { api } from "../api";

export const pullsKeys = {
  all: (wsId: string) => ["pulls", wsId] as const,
  list: (wsId: string) => [...pullsKeys.all(wsId), "list"] as const,
  insights: (wsId: string, repo?: string) =>
    [...pullsKeys.all(wsId), "insights", repo ?? "all"] as const,
  hidden: (wsId: string) => [...pullsKeys.all(wsId), "hidden"] as const,
  views: (wsId: string) => [...pullsKeys.all(wsId), "views"] as const,
};

/** How often the list refetches while the server reports a sync pending. */
export const PENDING_POLL_MS = 5000;

export const pullsListOptions =(wsId: string) =>
  queryOptions({
    queryKey: pullsKeys.list(wsId),
    queryFn: () => api.listPulls(),
    enabled: !!wsId,
    // A sync that changes nothing publishes no pr_hub:changed event, so poll
    // while one is pending to learn when it ends.
    refetchInterval: (query) => (query.state.data?.pending ? PENDING_POLL_MS : false),
  });

export const pullsInsightsOptions = (wsId: string, repo?: string) =>
  queryOptions({
    queryKey: pullsKeys.insights(wsId, repo),
    queryFn: () => api.getPullsInsights(repo),
    enabled: !!wsId,
  });

export const pullsHiddenReposOptions = (wsId: string) =>
  queryOptions({
    queryKey: pullsKeys.hidden(wsId),
    queryFn: () => api.listPullsHiddenRepos(),
    enabled: !!wsId,
  });

export const pullsViewsOptions = (wsId: string) =>
  queryOptions({
    queryKey: pullsKeys.views(wsId),
    queryFn: () => api.listPullsViews(),
    enabled: !!wsId,
  });
