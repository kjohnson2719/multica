"use client";

import {
  useCallback,
  useMemo,
  useRef,
  useState,
  useSyncExternalStore,
  type KeyboardEvent,
} from "react";
import { useQuery } from "@tanstack/react-query";
import {
  AlertCircle,
  BarChart3,
  Bell,
  Bot,
  Clock,
  Eye,
  GitPullRequest,
  Hash,
  Layers,
  Link2,
  TriangleAlert,
  User,
  X,
} from "@multica/ui/icons";
import { Button } from "@multica/ui/components/ui/button";
import { Skeleton } from "@multica/ui/components/ui/skeleton";
import { IconButton } from "@multica/ui/components/common/icon-button";
import { useFeatureEnabled } from "@multica/core/config";
import { PR_HUB_FLAG } from "@multica/core/feature-flags/keys";
import { useCurrentWorkspace, useWorkspacePaths } from "@multica/core/paths";
import { useCurrentMember } from "@multica/core/permissions";
import { BUILTIN_VIEWS, inView, matches } from "@multica/core/pulls/logic";
import { pullsListOptions, pullsViewsOptions } from "@multica/core/pulls/queries";
import type { PullItem, PullsSavedView } from "@multica/core/types";
import { useT, useTimeAgo } from "../../i18n";
import { CollectionPageState } from "../../layout/collection-page";
import { PageHeader } from "../../layout/page-header";
import { AppLink } from "../../navigation";
import { prKey } from "../copy";
import { usePullActions } from "../use-pull-actions";
import { usePullsSelectedPr, usePullsUrlState } from "../use-pulls-url-state";
import { BulkBar } from "./bulk-bar";
import { ChartBand } from "./chart-band";
import { DetailPane } from "./detail-pane";
import { FilterBar } from "./filter-bar";
import { InsightsView } from "./insights-view";
import { PullsList } from "./pulls-list";

const EMPTY_ITEMS: PullItem[] = [];
const EMPTY_VIEWS: PullsSavedView[] = [];
const BUILTIN = new Set<string>(BUILTIN_VIEWS);
/** Views that follow the viewer's GitHub login and need it connected. */
const VIEWER_VIEWS = new Set<string>(["needs", "mine", "review"]);

const VIEW_ICONS: Record<string, typeof Bell> = {
  needs: Bell,
  mine: User,
  review: Eye,
  everyone: GitPullRequest,
  insights: BarChart3,
  agents: Bot,
  unlinked: Link2,
  quiet: Clock,
};

const BAND_KEY = "multica.pulls.band";
const bandListeners = new Set<() => void>();

function readBand(): boolean {
  try {
    return window.localStorage.getItem(BAND_KEY) !== "off";
  } catch {
    return true;
  }
}

function subscribeBand(listener: () => void) {
  bandListeners.add(listener);
  window.addEventListener("storage", listener);
  return () => {
    bandListeners.delete(listener);
    window.removeEventListener("storage", listener);
  };
}

/** Whether the chart band shows: a per-browser preference, on by default. */
function useBandPreference(): [boolean, (open: boolean) => void] {
  const open = useSyncExternalStore(subscribeBand, readBand, () => true);
  const setOpen = useCallback((next: boolean) => {
    try {
      window.localStorage.setItem(BAND_KEY, next ? "on" : "off");
    } catch {
      // Storage is unavailable; the preference lasts until the page reloads.
    }
    for (const listener of bandListeners) listener();
  }, []);
  return [open, setOpen];
}

/** Repos the last sync could not reach; their rows are the last known ones. */
function StaleReposNotice({ repos }: { repos: string[] }) {
  const { t } = useT("pulls");
  const [dismissed, setDismissed] = useState<string | null>(null);
  const key = repos.join(" ");
  if (dismissed === key) return null;
  return (
    <div
      role="status"
      className="mx-[var(--page-padding-x,var(--space-md,1rem))] mt-2 flex items-start gap-2 rounded-md bg-warning/10 py-2 pr-1 pl-3 text-caption"
    >
      <TriangleAlert className="mt-0.5 size-3.5 shrink-0 text-warning" />
      <div className="min-w-0 flex-1">
        <p>{t(($) => $.page.stale, { count: repos.length })}</p>
        <details className="mt-1 text-muted-foreground">
          <summary className="cursor-pointer select-none">{t(($) => $.page.stale_repos)}</summary>
          <ul className="mt-1 space-y-0.5 font-mono">
            {repos.map((repo) => (
              <li key={repo}>{repo}</li>
            ))}
          </ul>
        </details>
      </div>
      <IconButton
        label={t(($) => $.page.dismiss)}
        size="icon-xs"
        className="text-muted-foreground"
        onClick={() => setDismissed(key)}
      >
        <X />
      </IconButton>
    </div>
  );
}

/**
 * The Pull requests page. With the hub flag off, or for a guest, a direct
 * link renders a notice and fetches nothing; until the viewer's membership
 * is known it renders only the header, so a guest never fetches either.
 */
export function PullsPage() {
  const { t } = useT("pulls");
  const wsId = useCurrentWorkspace()?.id ?? "";
  const enabled = useFeatureEnabled(PR_HUB_FLAG, false);
  const { role, isLoading } = useCurrentMember(wsId);
  if (enabled && !isLoading && role !== "guest") return <PullsPageContent wsId={wsId} />;
  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <PageHeader>
        <h1 className="min-w-0 flex-1 truncate text-body font-medium">{t(($) => $.page.title)}</h1>
      </PageHeader>
      {(!enabled || !isLoading) && (
        <CollectionPageState icon={GitPullRequest} title={t(($) => $.page.disabled)} />
      )}
    </div>
  );
}

/** Placeholder rows while the list loads, at the list's row height. */
function ListSkeleton() {
  const { t } = useT("pulls");
  return (
    <div role="status" aria-busy="true" aria-label={t(($) => $.page.loading)}>
      {Array.from({ length: 8 }, (_, i) => (
        <div
          key={i}
          className="flex h-[var(--issue-row-height)] items-center gap-3 px-[var(--issue-row-padding-x,1rem)]"
        >
          <Skeleton className="size-3.5 shrink-0" />
          <Skeleton className="h-3.5 w-20 shrink-0" />
          <Skeleton className="h-3.5 w-64 max-w-full" />
        </div>
      ))}
    </div>
  );
}

function useViewLabel(view: string, savedViews: PullsSavedView[]): string {
  const { t } = useT("pulls");
  switch (view) {
    case "needs":
    case "mine":
    case "review":
    case "everyone":
    case "insights":
      return t(($) => $.views[view]);
    case "agents":
      return t(($) => $.saved_views.opened_by_agents);
    case "unlinked":
      return t(($) => $.saved_views.no_linked_issue);
    case "quiet":
      return t(($) => $.saved_views.quiet);
    default:
      return savedViews.find((v) => v.id === view)?.name ?? t(($) => $.page.title);
  }
}

function PullsPageContent({ wsId }: { wsId: string }) {
  const { t } = useT("pulls");
  const timeAgo = useTimeAgo();
  const { state, set } = usePullsUrlState();
  const [selectedKey, select] = usePullsSelectedPr();
  const [band, setBand] = useBandPreference();
  const actions = usePullActions();
  const paths = useWorkspacePaths();
  const listRef = useRef<HTMLDivElement>(null);

  const { data: list, isError, refetch } = useQuery(pullsListOptions(wsId));
  const { data: savedViews = EMPTY_VIEWS } = useQuery(pullsViewsOptions(wsId));
  const items = list?.items ?? EMPTY_ITEMS;
  const viewer = list?.viewer_login ?? null;
  const notConnected = !!list && list.viewer_login === null && VIEWER_VIEWS.has(state.view);
  const insights = state.view === "insights";
  const label = useViewLabel(state.view, savedViews);
  const Icon = VIEW_ICONS[state.view] ?? Layers;

  const scoped = useMemo(
    () => (state.repo ? items.filter((pr) => pr.repo === state.repo) : items),
    [items, state.repo],
  );
  // A saved view's filters are already in the URL, so it lists like Everyone.
  const viewKey = BUILTIN.has(state.view) ? state.view : "everyone";
  // One clock reading per change keeps the rows (and their ages) stable between
  // renders. The chart band counts the view before its status filter.
  const { rows, bandRows, now } = useMemo(() => {
    const at = Date.now();
    const filters = { author: state.author, issue: state.issue };
    const beforeStatus = scoped.filter(
      (pr) => inView(pr, viewKey, viewer, at) && matches(pr, filters, state.q),
    );
    return {
      now: at,
      bandRows: beforeStatus,
      rows: state.status
        ? beforeStatus.filter((pr) => matches(pr, { status: state.status }, ""))
        : beforeStatus,
    };
  }, [scoped, viewKey, viewer, state.author, state.status, state.issue, state.q]);
  const authors = useMemo(
    () =>
      [...new Set(scoped.flatMap((pr) => (pr.author ? [pr.author] : [])))].sort((a, b) =>
        a.localeCompare(b, undefined, { sensitivity: "base" }),
      ),
    [scoped],
  );

  const [checked, setChecked] = useState<ReadonlySet<string>>(new Set());
  const [anchor, setAnchor] = useState<string | null>(null);
  // Checked rows a filter or a refresh hides stop being checked, so Esc and
  // the bulk bar never act on rows the viewer cannot see.
  const [rowsSeen, setRowsSeen] = useState(rows);
  if (rowsSeen !== rows) {
    setRowsSeen(rows);
    const shown = new Set(rows.map(prKey));
    if ([...checked].some((key) => !shown.has(key))) {
      setChecked(new Set([...checked].filter((key) => shown.has(key))));
    }
  }
  const picked = useMemo(() => rows.filter((pr) => checked.has(prKey(pr))), [rows, checked]);
  const selected = selectedKey ? items.find((pr) => prKey(pr) === selectedKey) : undefined;

  const onCheck = useCallback((keys: string[], on: boolean, next: string) => {
    setChecked((current) => {
      const updated = new Set(current);
      for (const key of keys) {
        if (on) updated.add(key);
        else updated.delete(key);
      }
      return updated;
    });
    setAnchor(next);
  }, []);

  const clearChecked = () => {
    setChecked(new Set());
    setAnchor(null);
  };

  // Closing the pane unmounts whatever had focus in it, so focus returns to
  // the list and its keys (j/k/x/o/c) keep working.
  const closeDetail = () => {
    select(null);
    listRef.current?.focus();
  };

  // Esc closes the row menu first (the menu does that itself), then clears
  // the checked rows (and the shift-click anchor), then closes the detail pane.
  const onKeyDown = (event: KeyboardEvent) => {
    if (event.key !== "Escape") return;
    const target = event.target as Element;
    if (target.closest?.("[data-slot=context-menu-content]")) return;
    if (checked.size > 0) {
      event.preventDefault();
      clearChecked();
    } else if (selectedKey) {
      event.preventDefault();
      closeDetail();
    }
  };

  const synced = list?.pending
    ? t(($) => $.page.refreshing)
    : list?.synced_at
      ? t(($) => $.page.synced, { time: timeAgo(list.synced_at) })
      : null;

  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <PageHeader>
        <div className="flex min-w-0 flex-1 items-center gap-2">
          <h1 className="flex min-w-0 items-center gap-2 text-body font-medium">
            <Icon className="size-4 shrink-0 text-muted-foreground" />
            <span className="truncate">{label}</span>
            {!insights && list && (
              <span className="text-caption font-normal tabular-nums text-muted-foreground">
                {rows.length}
              </span>
            )}
          </h1>
          {state.repo && (
            <span className="flex h-6 min-w-0 items-center gap-1 rounded-md bg-muted pl-2 pr-0.5 text-caption">
              <span className="truncate">{state.repo}</span>
              <IconButton
                label={t(($) => $.page.repo_scope_clear)}
                size="icon-xs"
                className="text-muted-foreground"
                onClick={() => set({ repo: null })}
              >
                <X />
              </IconButton>
            </span>
          )}
        </div>
        {synced && <span className="shrink-0 text-caption text-muted-foreground">{synced}</span>}
        {!insights && (
          <>
            <Button
              variant="ghost"
              size="sm"
              aria-pressed={band}
              onClick={() => setBand(!band)}
              className="aria-pressed:bg-muted aria-pressed:text-foreground"
            >
              <BarChart3 />
              {t(($) => $.page.charts)}
            </Button>
            <Button
              variant="ghost"
              size="sm"
              title={t(($) => $.page.copy_shown_hint)}
              disabled={rows.length === 0}
              onClick={() => actions.copySlackLinks(rows)}
            >
              <Hash />
              {t(($) => $.page.copy_shown)}
            </Button>
          </>
        )}
      </PageHeader>

      {insights ? (
        <InsightsView
          wsId={wsId}
          repo={state.repo}
          onAuthor={(author) => set({ view: "everyone", author })}
        />
      ) : (
        <>
          {list && list.stale_repos.length > 0 && <StaleReposNotice repos={list.stale_repos} />}
          <FilterBar state={state} authors={authors} viewer={viewer} onChange={set} />
          <div className="flex min-h-0 flex-1" onKeyDown={onKeyDown}>
            <div className="relative flex min-w-0 flex-1 flex-col">
              {/* The status mix of this view, while Charts is on and no PR is open. */}
              {band && !selected && (
                <ChartBand
                  rows={bandRows}
                  now={now}
                  status={state.status}
                  onStatus={(status) => set({ status })}
                />
              )}
              <div className="@container min-h-0 flex-1 overflow-y-auto">
                {!list && isError ? (
                  <CollectionPageState
                    role="alert"
                    tone="destructive"
                    icon={AlertCircle}
                    size="compact"
                    title={t(($) => $.page.load_failed)}
                    actions={
                      <Button type="button" variant="outline" size="sm" onClick={() => refetch()}>
                        {t(($) => $.page.retry)}
                      </Button>
                    }
                  />
                ) : !list ? (
                  <ListSkeleton />
                ) : notConnected ? (
                  <CollectionPageState
                    icon={User}
                    size="compact"
                    title={t(($) => $.page.connect_title)}
                    description={t(($) => $.page.connect_hint)}
                    actions={
                      <Button
                        size="sm"
                        variant="outline"
                        render={<AppLink href={`${paths.settings()}?tab=profile`} />}
                        nativeButton={false}
                      >
                        {t(($) => $.panel.connect)}
                      </Button>
                    }
                  />
                ) : (
                  <PullsList
                    listRef={listRef}
                    rows={rows}
                    now={now}
                    group={state.group}
                    view={state.view}
                    viewer={viewer}
                    unfiltered={
                      !state.repo && !state.author && !state.status && !state.issue && !state.q
                    }
                    checked={checked}
                    selectedKey={selectedKey}
                    actions={actions}
                    onSelect={select}
                    onCheck={onCheck}
                    anchor={anchor}
                    onShowRepo={(repo) => set({ repo })}
                    onShowAuthor={(author) => set({ view: "everyone", author })}
                  />
                )}
              </div>
              <BulkBar
                picked={picked}
                viewer={viewer}
                actions={actions}
                onClear={clearChecked}
              />
            </div>
            {/* Keyed by PR so picker and pending mutation state stay with their PR. */}
            {selected && (
              <DetailPane key={prKey(selected)} pr={selected} viewer={viewer} onClose={closeDetail} />
            )}
          </div>
        </>
      )}
    </div>
  );
}
