import { useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "../api";
import { useWorkspaceId } from "../hooks";
import type {
  CreatePullsViewInput,
  HandOffPullResponse,
  Issue,
  LinkPullIssueResponse,
  PullsHandoffKind,
  PullsSavedView,
  UpdatePullsViewInput,
} from "../types";
import { pullsKeys } from "./queries";

// Callers pass toasts and follow-up work here so they live on useMutation's own
// callbacks and still run when the calling row or dialog unmounts before the
// request settles. Nothing is written optimistically: the hub refetches from
// the server on settle.
export interface PullsMutationOptions<TData> {
  onSuccess?: (data: TData) => void;
  onError?: (error: Error) => void;
}

function usePullsSettle() {
  const qc = useQueryClient();
  const wsId = useWorkspaceId();
  return () => qc.invalidateQueries({ queryKey: pullsKeys.all(wsId) });
}

export function useLinkPullIssue(opts: PullsMutationOptions<LinkPullIssueResponse> = {}) {
  const settle = usePullsSettle();
  return useMutation({
    mutationFn: (v: { repo: string; number: number; issueId: string }) =>
      api.linkPullIssue(v.repo, v.number, v.issueId),
    onSuccess: opts.onSuccess,
    onError: opts.onError,
    onSettled: settle,
  });
}

export function useCreateIssueFromPull(opts: PullsMutationOptions<Issue> = {}) {
  const settle = usePullsSettle();
  return useMutation({
    mutationFn: (v: { repo: string; number: number }) =>
      api.createIssueFromPull(v.repo, v.number),
    onSuccess: opts.onSuccess,
    onError: opts.onError,
    onSettled: settle,
  });
}

export function useHandOffPull(opts: PullsMutationOptions<HandOffPullResponse> = {}) {
  const settle = usePullsSettle();
  return useMutation({
    mutationFn: (v: { repo: string; number: number; kind: PullsHandoffKind; agentId: string }) =>
      api.handOffPull(v.repo, v.number, v.kind, v.agentId),
    onSuccess: opts.onSuccess,
    onError: opts.onError,
    onSettled: settle,
  });
}

export function useSetPullsHiddenRepos(opts: PullsMutationOptions<string[]> = {}) {
  const settle = usePullsSettle();
  return useMutation({
    mutationFn: (repos: string[]) => api.setPullsHiddenRepos(repos),
    onSuccess: opts.onSuccess,
    onError: opts.onError,
    onSettled: settle,
  });
}

export function useCreatePullsView(opts: PullsMutationOptions<PullsSavedView> = {}) {
  const settle = usePullsSettle();
  return useMutation({
    mutationFn: (input: CreatePullsViewInput) => api.createPullsView(input),
    onSuccess: opts.onSuccess,
    onError: opts.onError,
    onSettled: settle,
  });
}

export function useUpdatePullsView(opts: PullsMutationOptions<PullsSavedView> = {}) {
  const settle = usePullsSettle();
  return useMutation({
    mutationFn: (v: { id: string; input: UpdatePullsViewInput }) =>
      api.updatePullsView(v.id, v.input),
    onSuccess: opts.onSuccess,
    onError: opts.onError,
    onSettled: settle,
  });
}

export function useDeletePullsView(opts: PullsMutationOptions<void> = {}) {
  const settle = usePullsSettle();
  return useMutation({
    mutationFn: (id: string) => api.deletePullsView(id),
    onSuccess: opts.onSuccess,
    onError: opts.onError,
    onSettled: settle,
  });
}

export function useRefreshPulls(opts: PullsMutationOptions<void> = {}) {
  const settle = usePullsSettle();
  return useMutation({
    mutationFn: () => api.refreshPulls(),
    onSuccess: opts.onSuccess,
    onError: opts.onError,
    onSettled: settle,
  });
}
