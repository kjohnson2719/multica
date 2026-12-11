"use client";

import { useMemo, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { toast } from "sonner";
import {
  BarChart3,
  Bell,
  BookOpen,
  Bot,
  ChevronDown,
  Clock,
  Eye,
  GitPullRequest,
  Layers,
  Link2,
  MoreHorizontal,
  Pencil,
  Plus,
  RefreshCw,
  Trash2,
  User,
} from "@multica/ui/icons";
import { cn } from "@multica/ui/lib/utils";
import { IconButton } from "@multica/ui/components/common/icon-button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@multica/ui/components/ui/dropdown-menu";
import { useFeatureEnabled } from "@multica/core/config";
import { PR_HUB_FLAG } from "@multica/core/feature-flags/keys";
import { useCurrentWorkspace, useWorkspacePaths } from "@multica/core/paths";
import { useCurrentMember } from "@multica/core/permissions";
import { inView, matches, type PullFilters } from "@multica/core/pulls/logic";
import {
  useCreatePullsView,
  useDeletePullsView,
  useRefreshPulls,
  useSetPullsHiddenRepos,
  useUpdatePullsView,
} from "@multica/core/pulls/mutations";
import {
  pullsHiddenReposOptions,
  pullsListOptions,
  pullsViewsOptions,
} from "@multica/core/pulls/queries";
import type { PullItem, PullsSavedView, PullsViewFilters } from "@multica/core/types";
import { useT } from "../../i18n";
import { shouldOpenRowMenu, useRowMenu } from "../../common/point-menu";
import { ViewNameInput } from "../../issue-views/view-name-input";
import { usePullsUrlState, type PullsUrlState } from "../../pulls/use-pulls-url-state";
import {
  PANEL_ROW_CLASS,
  PanelBody,
  PanelCount,
  PanelHeader,
  PanelLink,
  PanelList,
  PanelSection,
  panelRowAnchor,
  panelRowStateClass,
} from "../panel-nav";
import { TREE_ROW_BUTTON_CLASS } from "./sidebar-tree";

const EMPTY_ITEMS: PullItem[] = [];
const EMPTY_VIEWS: PullsSavedView[] = [];
const EMPTY_REPOS: string[] = [];
const TOP_REPOS = 6;

const ROW_MENU_CLASS = cn(
  TREE_ROW_BUTTON_CLASS,
  "text-muted-foreground opacity-0 group-hover/row:opacity-100 data-[popup-open]:opacity-100 [@media(pointer:coarse)]:opacity-100",
);
const ROW_COUNT_CLASS =
  "transition-opacity group-focus-within/row:opacity-0 group-hover/row:opacity-0 group-has-[[data-popup-open]]/row:opacity-0 [@media(pointer:coarse)]:opacity-0";

const MAIN_VIEWS = [
  { key: "needs", icon: Bell, counted: true },
  { key: "mine", icon: User, counted: true },
  { key: "review", icon: Eye, counted: true },
  { key: "everyone", icon: GitPullRequest, counted: true },
  { key: "insights", icon: BarChart3, counted: false },
] as const;
const NEEDS_VIEWER = new Set<string>(["needs", "mine", "review"]);

const BUILTIN_SAVED = [
  { key: "agents", icon: Bot },
  { key: "unlinked", icon: Link2 },
  { key: "quiet", icon: Clock },
] as const;

const COUNTED_KEYS = ["needs", "mine", "review", "everyone", "agents", "unlinked", "quiet"];

function issueFilter(value: string | undefined): "linked" | "unlinked" | null {
  return value === "linked" || value === "unlinked" ? value : null;
}

/** A saved view's filters as the URL patch that applies them. */
function viewPatch(view: PullsSavedView): Partial<PullsUrlState> {
  const f = view.filters;
  return {
    view: view.id,
    repo: f.repo || null,
    author: f.author || null,
    status: f.status || null,
    issue: issueFilter(f.issue),
    q: f.q ?? "",
    group: f.group === "repo" || f.group === "none" ? f.group : "status",
  };
}

function savedViewCount(items: PullItem[], view: PullsSavedView): number {
  const f = view.filters;
  const filters: PullFilters = {
    author: f.author || null,
    status: f.status || null,
    issue: issueFilter(f.issue),
  };
  return items.filter(
    (pr) => (!f.repo || pr.repo === f.repo) && matches(pr, filters, f.q ?? ""),
  ).length;
}

/** The ⋯ button at the end of a row; it takes the count's place on hover. */
function RowMenu({
  label,
  count,
  state,
  children,
}: {
  label: string;
  count: number;
  state: ReturnType<typeof useRowMenu>;
  children: React.ReactNode;
}) {
  return (
    <span className="relative flex h-5 min-w-5 items-center justify-end">
      <PanelCount value={count} className={ROW_COUNT_CLASS} />
      <DropdownMenu open={state.menu.open} onOpenChange={state.onOpenChange}>
        <DropdownMenuTrigger
          render={
            <button
              type="button"
              aria-label={label}
              onPointerDown={(event) => event.stopPropagation()}
              className={cn(ROW_MENU_CLASS, "absolute right-0")}
            />
          }
        >
          <MoreHorizontal className="size-3.5" />
        </DropdownMenuTrigger>
        <DropdownMenuContent
          align="start"
          side={state.menu.point ? "bottom" : "right"}
          anchor={state.anchor}
          className="w-auto min-w-48"
        >
          {children}
        </DropdownMenuContent>
      </DropdownMenu>
    </span>
  );
}

function NameRow({
  initial,
  onCommit,
  onDone,
}: {
  initial: string;
  onCommit: (name: string) => void;
  onDone: () => void;
}) {
  return (
    <li>
      <div {...panelRowAnchor(false)} className={cn(PANEL_ROW_CLASS, panelRowStateClass(false), "py-1")}>
        <Layers className="size-4 shrink-0" />
        <ViewNameInput initial={initial} onCommit={onCommit} onDone={onDone} className="w-full" />
      </div>
    </li>
  );
}

function SavedViewRow({
  view,
  count,
  active,
  href,
  canManage,
  renaming,
  onRename,
  onRenameDone,
}: {
  view: PullsSavedView;
  count: number;
  active: boolean;
  href: string;
  canManage: boolean;
  renaming: boolean;
  onRename: () => void;
  onRenameDone: () => void;
}) {
  const { t } = useT("pulls");
  const rowMenu = useRowMenu();
  const update = useUpdatePullsView({
    onError: () => toast.error(t(($) => $.panel.toast_rename_failed)),
  });
  const remove = useDeletePullsView({
    onError: () => toast.error(t(($) => $.panel.toast_delete_failed)),
  });

  if (renaming) {
    return (
      <NameRow
        initial={view.name}
        onCommit={(name) => update.mutate({ id: view.id, input: { name: name.trim() } })}
        onDone={onRenameDone}
      />
    );
  }
  return (
    <PanelLink
      href={href}
      icon={<Layers />}
      label={view.name}
      active={active}
      onContextMenu={
        canManage
          ? (event) => {
              if (shouldOpenRowMenu(event)) rowMenu.openAtPointer(event);
            }
          : undefined
      }
      trailing={
        canManage ? (
          <RowMenu label={t(($) => $.panel.view_actions, { name: view.name })} count={count} state={rowMenu}>
            <DropdownMenuItem onClick={onRename}>
              <Pencil className="size-3.5" />
              {t(($) => $.panel.rename)}
            </DropdownMenuItem>
            <DropdownMenuSeparator />
            <DropdownMenuItem variant="destructive" onClick={() => remove.mutate(view.id)}>
              <Trash2 className="size-3.5" />
              {t(($) => $.panel.delete)}
            </DropdownMenuItem>
          </RowMenu>
        ) : (
          <PanelCount value={count} />
        )
      }
    />
  );
}

function RepoRow({
  repo,
  count,
  active,
  href,
  canHide,
  onHide,
}: {
  repo: string;
  count: number;
  active: boolean;
  href: string;
  canHide: boolean;
  onHide: () => void;
}) {
  const { t } = useT("pulls");
  const rowMenu = useRowMenu();
  return (
    <PanelLink
      href={href}
      icon={<BookOpen />}
      label={repo}
      active={active}
      onContextMenu={
        canHide
          ? (event) => {
              if (shouldOpenRowMenu(event)) rowMenu.openAtPointer(event);
            }
          : undefined
      }
      trailing={
        canHide ? (
          <RowMenu label={t(($) => $.panel.repo_actions, { name: repo })} count={count} state={rowMenu}>
            <DropdownMenuItem onClick={onHide}>
              <Eye className="size-3.5" />
              {t(($) => $.panel.hide_repo)}
            </DropdownMenuItem>
          </RowMenu>
        ) : (
          <PanelCount value={count} />
        )
      }
    />
  );
}

const TEXT_BUTTON_CLASS =
  "rounded-nav-item px-3 py-1 text-left text-caption text-muted-foreground outline-none hover:text-foreground focus-visible:outline-2 focus-visible:outline-solid focus-visible:outline-ring";

/**
 * The Pull requests panel. Like the page, it fetches nothing with the hub flag
 * off, for a guest, or before the viewer's membership is known; it then shows
 * only its header.
 */
export function PullsPanel() {
  const { t } = useT("layout");
  const wsId = useCurrentWorkspace()?.id ?? "";
  const enabled = useFeatureEnabled(PR_HUB_FLAG, false);
  const { role, isLoading } = useCurrentMember(wsId);
  if (enabled && !isLoading && role !== "guest") return <PullsPanelContent wsId={wsId} />;
  return <PanelHeader title={t(($) => $.nav.pulls)} />;
}

function PullsPanelContent({ wsId }: { wsId: string }) {
  const { t } = useT("layout");
  const { t: tp } = useT("pulls");
  const p = useWorkspacePaths();
  const { state, set, hrefFor } = usePullsUrlState();
  const { role, userId } = useCurrentMember(wsId);
  const isAdmin = role === "owner" || role === "admin";

  const { data: list } = useQuery(pullsListOptions(wsId));
  const { data: views = EMPTY_VIEWS } = useQuery(pullsViewsOptions(wsId));
  const { data: hiddenData, isSuccess: hiddenLoaded } = useQuery({
    ...pullsHiddenReposOptions(wsId),
    enabled: !!wsId && isAdmin,
  });
  // Hide rewrites the whole list, so it is offered only once the stored list is known.
  const hidden = hiddenData ?? EMPTY_REPOS;
  const items = list?.items ?? EMPTY_ITEMS;
  const viewer = list?.viewer_login ?? null;
  const notConnected = !!list && viewer === null;

  const [creating, setCreating] = useState(false);
  const [renamingId, setRenamingId] = useState<string | null>(null);
  const [allRepos, setAllRepos] = useState(false);
  const [hiddenOpen, setHiddenOpen] = useState(false);

  const refresh = useRefreshPulls({
    onError: () => toast.error(tp(($) => $.panel.toast_refresh_failed)),
  });
  const createView = useCreatePullsView({
    onSuccess: (view) => set({ view: view.id }),
    onError: () => toast.error(tp(($) => $.panel.toast_save_failed)),
  });
  const hide = useSetPullsHiddenRepos({
    onError: () => toast.error(tp(($) => $.panel.toast_hide_failed)),
  });
  const unhide = useSetPullsHiddenRepos({
    onError: () => toast.error(tp(($) => $.panel.toast_unhide_failed)),
  });

  // Counts follow the repo scope, so they match what the list then shows.
  const counts = useMemo(() => {
    const now = Date.now();
    const scoped = state.repo ? items.filter((pr) => pr.repo === state.repo) : items;
    const byView: Record<string, number> = {};
    for (const key of COUNTED_KEYS) {
      byView[key] = scoped.filter((pr) => inView(pr, key, viewer, now)).length;
    }
    return byView;
  }, [items, viewer, state.repo]);

  const repos = useMemo(() => {
    const tally = new Map<string, number>();
    for (const pr of items) tally.set(pr.repo, (tally.get(pr.repo) ?? 0) + 1);
    return [...tally]
      .map(([name, count]) => ({ name, count }))
      .sort((a, b) => b.count - a.count || a.name.localeCompare(b.name));
  }, [items]);
  const shownRepos = allRepos ? repos : repos.slice(0, TOP_REPOS);

  const builtinLabel = (key: (typeof BUILTIN_SAVED)[number]["key"]) =>
    key === "agents"
      ? tp(($) => $.saved_views.opened_by_agents)
      : key === "unlinked"
        ? tp(($) => $.saved_views.no_linked_issue)
        : tp(($) => $.saved_views.quiet);

  const saveCurrent = (name: string) => {
    const filters: PullsViewFilters = { group: state.group };
    if (state.repo) filters.repo = state.repo;
    if (state.author) filters.author = state.author;
    if (state.status) filters.status = state.status;
    if (state.issue) filters.issue = state.issue;
    if (state.q) filters.q = state.q;
    createView.mutate({ name: name.trim(), filters });
  };

  return (
    <>
      <PanelHeader title={t(($) => $.nav.pulls)}>
        <IconButton
          label={tp(($) => $.panel.refresh)}
          tooltipSide="bottom"
          className="text-muted-foreground"
          disabled={refresh.isPending}
          onClick={() => refresh.mutate()}
        >
          <RefreshCw />
        </IconButton>
      </PanelHeader>
      <PanelBody>
        <PanelList>
          {MAIN_VIEWS.map(({ key, icon: Icon, counted }) => (
            <PanelLink
              key={key}
              href={hrefFor({ view: key })}
              icon={<Icon />}
              label={tp(($) => $.views[key])}
              active={state.view === key}
              trailing={
                counted && !(notConnected && NEEDS_VIEWER.has(key)) ? (
                  <PanelCount
                    value={counts[key] ?? 0}
                    className={key === "needs" ? "text-brand" : undefined}
                  />
                ) : undefined
              }
            />
          ))}
          {notConnected && (
            <PanelLink
              href={`${p.settings()}?tab=profile`}
              icon={<User />}
              label={tp(($) => $.panel.connect)}
              active={false}
              className="text-muted-foreground"
            />
          )}
        </PanelList>

        <PanelSection
          label={t(($) => $.panels.pulls.views)}
          action={
            <IconButton
              label={tp(($) => $.panel.new_view)}
              size="icon-xs"
              className="text-muted-foreground"
              onClick={() => setCreating(true)}
            >
              <Plus />
            </IconButton>
          }
        >
          <PanelList>
            {BUILTIN_SAVED.map(({ key, icon: Icon }) => (
              <PanelLink
                key={key}
                href={hrefFor({ view: key })}
                icon={<Icon />}
                label={builtinLabel(key)}
                active={state.view === key}
                trailing={<PanelCount value={counts[key] ?? 0} />}
              />
            ))}
            {views.map((view) => (
              <SavedViewRow
                key={view.id}
                view={view}
                count={savedViewCount(items, view)}
                active={state.view === view.id}
                href={hrefFor(viewPatch(view))}
                canManage={isAdmin || (!!userId && view.created_by === userId)}
                renaming={renamingId === view.id}
                onRename={() => setRenamingId(view.id)}
                onRenameDone={() => setRenamingId(null)}
              />
            ))}
            {creating && (
              <NameRow initial="" onCommit={saveCurrent} onDone={() => setCreating(false)} />
            )}
          </PanelList>
        </PanelSection>

        <PanelSection label={t(($) => $.panels.pulls.repos)}>
          <PanelList>
            {shownRepos.map(({ name, count }) => (
              <RepoRow
                key={name}
                repo={name}
                count={count}
                active={state.repo === name}
                href={hrefFor({ repo: state.repo === name ? null : name })}
                canHide={isAdmin && hiddenLoaded}
                onHide={() =>
                  hide.mutateAsync([...hidden, name]).then(
                    () => {
                      if (state.repo === name) set({ repo: null });
                    },
                    () => {},
                  )
                }
              />
            ))}
          </PanelList>
          {repos.length > TOP_REPOS && (
            <button
              type="button"
              onClick={() => setAllRepos((open) => !open)}
              className={cn(TEXT_BUTTON_CLASS, "mt-px w-full")}
            >
              {allRepos
                ? tp(($) => $.panel.show_fewer)
                : tp(($) => $.panel.show_all, { count: repos.length })}
            </button>
          )}
          {isAdmin && hidden.length > 0 && (
            <>
              <button
                type="button"
                aria-expanded={hiddenOpen}
                onClick={() => setHiddenOpen((open) => !open)}
                className={cn(TEXT_BUTTON_CLASS, "mt-px flex w-full items-center gap-1")}
              >
                <ChevronDown
                  className={cn("size-3.5 shrink-0 transition-[rotate]", !hiddenOpen && "-rotate-90")}
                />
                {tp(($) => $.panel.hidden_repos, { count: hidden.length })}
              </button>
              {hiddenOpen && (
                <ul className="space-y-px">
                  {hidden.map((repo) => (
                    <li
                      key={repo}
                      className="flex items-center gap-2 rounded-nav-item py-1 pl-8 pr-3 text-caption text-muted-foreground"
                    >
                      <span className="min-w-0 flex-1 truncate">{repo}</span>
                      <button
                        type="button"
                        aria-label={tp(($) => $.panel.unhide_repo, { name: repo })}
                        onClick={() => unhide.mutate(hidden.filter((r) => r !== repo))}
                        className="shrink-0 rounded-md px-1 outline-none hover:text-foreground focus-visible:outline-2 focus-visible:outline-solid focus-visible:outline-ring"
                      >
                        {tp(($) => $.panel.unhide)}
                      </button>
                    </li>
                  ))}
                </ul>
              )}
            </>
          )}
        </PanelSection>
      </PanelBody>
    </>
  );
}
