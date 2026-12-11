"use client";

import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent,
  type MouseEvent,
  type Ref,
} from "react";
import { BookOpen, ChevronRight, CircleCheck, Search } from "@multica/ui/icons";
import { cn } from "@multica/ui/lib/utils";
import { Kbd, KbdGlyph } from "@multica/ui/components/ui/kbd";
import { attentionRank, GROUP_ORDER, statusGroup, type PullGroup } from "@multica/core/pulls/logic";
import type { PullItem } from "@multica/core/types";
import { useT } from "../../i18n";
import { CollectionPageState } from "../../layout/collection-page";
import { shouldOpenRowMenu, useRowMenu } from "../../common/point-menu";
import { prKey } from "../copy";
import type { PullActions } from "../use-pull-actions";
import { PullRow } from "./pull-row";
import { PullRowMenu } from "./pull-row-menu";

export type GroupMode = "status" | "repo" | "none";

export interface PullsGroup {
  /** A PullGroup id in status mode, the repo in repo mode, "" for the flat list. */
  key: string;
  rows: PullItem[];
}

const updatedAt = (pr: PullItem) => (pr.updated_at ? Date.parse(pr.updated_at) || 0 : 0);
const byUpdated = (a: PullItem, b: PullItem) => updatedAt(b) - updatedAt(a);
const byAttention = (a: PullItem, b: PullItem) =>
  attentionRank(a) - attentionRank(b) || byUpdated(a, b);

/**
 * Status groups follow GROUP_ORDER and list the latest update first; repo
 * groups go by name and list by attention; "none" is one flat list in
 * attention order. Empty groups are left out.
 */
export function groupPulls(rows: PullItem[], mode: GroupMode): PullsGroup[] {
  if (mode === "none") return rows.length ? [{ key: "", rows: [...rows].sort(byAttention) }] : [];
  if (mode === "repo") {
    const repos = [...new Set(rows.map((pr) => pr.repo))].sort((a, b) => a.localeCompare(b));
    return repos.map((repo) => ({
      key: repo,
      rows: rows.filter((pr) => pr.repo === repo).sort(byAttention),
    }));
  }
  return GROUP_ORDER.map((group) => ({
    key: group,
    rows: rows.filter((pr) => statusGroup(pr) === group).sort(byUpdated),
  })).filter((group) => group.rows.length > 0);
}

const isTyping = (target: EventTarget) =>
  target instanceof HTMLElement &&
  (target.isContentEditable || !!target.closest("input, textarea, select, [contenteditable='true']"));

function GroupHeader({
  label,
  count,
  icon,
  open,
  onToggle,
}: {
  label: string;
  count: number;
  icon: React.ReactNode;
  open: boolean;
  onToggle: () => void;
}) {
  return (
    <div className="sticky top-0 z-10 bg-page-canvas">
      <button
        type="button"
        aria-expanded={open}
        onClick={onToggle}
        className="group/trigger flex h-[var(--issue-group-header-height,2.5rem)] w-full items-center gap-2 rounded-issue-group-header bg-issue-group-header px-[var(--issue-row-padding-x,1rem)] text-left text-body font-medium outline-none transition-colors hover:bg-issue-group-header-hover focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-solid focus-visible:outline-ring"
      >
        <ChevronRight className="size-3.5 shrink-0 text-muted-foreground transition-transform duration-150 ease-ui-out motion-reduce:transition-none group-aria-expanded/trigger:rotate-90" />
        {icon}
        <span className="truncate">{label}</span>
        <span className="text-caption font-normal tabular-nums text-muted-foreground">{count}</span>
      </button>
    </div>
  );
}

export const GROUP_DOT: Record<PullGroup, string> = {
  needs_work: "bg-destructive",
  ready_to_merge: "bg-success",
  in_review: "bg-warning",
  approved: "bg-success/50",
  drafts: "bg-muted-foreground/50",
};

function KeyHints() {
  const { t } = useT("pulls");
  const hint = (keys: string[], label: string) => (
    <span className="flex items-center gap-1">
      {keys.map((key) => (
        <Kbd key={key} compact={key.length === 1}>
          {key === "shift" ? <KbdGlyph name="shift" /> : key}
        </Kbd>
      ))}
      <span>{label}</span>
    </span>
  );
  return (
    <div className="flex flex-wrap items-center gap-x-4 gap-y-1 px-[var(--issue-row-padding-x,1rem)] py-3 text-caption text-muted-foreground">
      {hint(["j", "k"], t(($) => $.keys.move))}
      {hint(["x"], t(($) => $.keys.select))}
      {hint(["shift"], t(($) => $.keys.range))}
      {hint(["o"], t(($) => $.keys.open))}
      {hint(["c"], t(($) => $.keys.copy))}
      {hint(["Esc"], t(($) => $.keys.close))}
    </div>
  );
}

export interface PullsListProps {
  rows: PullItem[];
  /** The clock reading the rows were filtered at; ages count from it. */
  now: number;
  group: GroupMode;
  view: string;
  viewer: string | null;
  /** No filter or search narrows the view, so an empty needs view means nothing waits. */
  unfiltered: boolean;
  checked: ReadonlySet<string>;
  selectedKey: string | null;
  actions: PullActions;
  onSelect: (key: string | null) => void;
  /** Checks or unchecks `keys` together; `anchor` is the row the next shift-click ranges from. */
  onCheck: (keys: string[], on: boolean, anchor: string) => void;
  anchor: string | null;
  onShowRepo: (repo: string) => void;
  onShowAuthor: (author: string) => void;
  /** The focusable list container, so the page can return focus to it. */
  listRef?: Ref<HTMLDivElement>;
}

export function PullsList({
  rows,
  now,
  group,
  view,
  viewer,
  unfiltered,
  checked,
  selectedKey,
  actions,
  onSelect,
  onCheck,
  anchor,
  onShowRepo,
  onShowAuthor,
  listRef,
}: PullsListProps) {
  const { t } = useT("pulls");
  const [collapsed, setCollapsed] = useState<ReadonlySet<string>>(new Set());
  const groups = useMemo(() => groupPulls(rows, group), [rows, group]);
  const order = useMemo(
    () => groups.flatMap((g) => (collapsed.has(g.key) ? [] : g.rows.map(prKey))),
    [groups, collapsed],
  );
  const byKey = useMemo(() => new Map(rows.map((pr) => [prKey(pr), pr])), [rows]);

  const rowMenu = useRowMenu();
  const [menuKey, setMenuKey] = useState<string | null>(null);
  const menuRow = menuKey ? (byKey.get(menuKey) ?? null) : null;
  const menuTargets = menuRow
    ? checked.has(menuKey!)
      ? rows.filter((pr) => checked.has(prKey(pr)))
      : [menuRow]
    : [];

  // Row callbacks read the latest selection through a ref, so they keep one
  // identity and the memoized rows only re-render when their own props change.
  const latest = useRef({ checked, anchor, order, onSelect, onCheck });
  useEffect(() => {
    latest.current = { checked, anchor, order, onSelect, onCheck };
  });

  const toggle = useCallback((key: string, shift: boolean) => {
    const { checked, anchor, order, onCheck } = latest.current;
    const from = anchor ? order.indexOf(anchor) : -1;
    const to = order.indexOf(key);
    if (shift && anchor && from !== -1 && to !== -1) {
      // A range takes the anchor row's state: it checks from a checked row
      // and unchecks from an unchecked one.
      onCheck(order.slice(Math.min(from, to), Math.max(from, to) + 1), checked.has(anchor), key);
      return;
    }
    onCheck([key], !checked.has(key), key);
  }, []);

  const onRowClick = useCallback(
    (key: string, event: MouseEvent) => {
      if (event.shiftKey) {
        toggle(key, true);
        return;
      }
      latest.current.onSelect(key);
    },
    [toggle],
  );

  const { openAtPointer } = rowMenu;
  const onMenu = useCallback(
    (key: string, event: MouseEvent) => {
      if (!shouldOpenRowMenu(event, { deferToContent: true })) return;
      setMenuKey(key);
      openAtPointer(event);
    },
    [openAtPointer],
  );

  const move = (step: 1 | -1) => {
    if (!order.length) return;
    const at = selectedKey ? order.indexOf(selectedKey) : -1;
    const next =
      at === -1 ? (step === 1 ? 0 : order.length - 1) : Math.max(0, Math.min(order.length - 1, at + step));
    const key = order[next]!;
    onSelect(key);
    document
      .querySelector(`[data-pull-key="${CSS.escape(key)}"]`)
      ?.scrollIntoView?.({ block: "nearest" });
  };

  const onKeyDown = (event: KeyboardEvent) => {
    // Keys pressed in the portaled row menu bubble here through React; they are the menu's.
    if (!event.currentTarget.contains(event.target as Node)) return;
    if (event.metaKey || event.ctrlKey || event.altKey || isTyping(event.target)) return;
    const selected = selectedKey ? byKey.get(selectedKey) : undefined;
    switch (event.key) {
      case "j":
      case "ArrowDown":
        event.preventDefault();
        move(1);
        break;
      case "k":
      case "ArrowUp":
        event.preventDefault();
        move(-1);
        break;
      case "x":
        if (selectedKey && selected) toggle(selectedKey, event.shiftKey);
        break;
      case "o":
        if (selected) actions.open([selected]);
        break;
      case "c":
        if (selected) actions.copyLinks([selected]);
        break;
    }
  };

  if (rows.length === 0) {
    const needsEmpty = view === "needs" && unfiltered;
    return (
      <CollectionPageState
        icon={needsEmpty ? CircleCheck : Search}
        size="compact"
        title={needsEmpty ? t(($) => $.page.empty_needs) : t(($) => $.page.empty_filtered)}
        description={
          needsEmpty ? t(($) => $.page.empty_needs_hint) : t(($) => $.page.empty_filtered_hint)
        }
      />
    );
  }

  const groupLabel = (key: string) =>
    group === "status" ? t(($) => $.groups[key as PullGroup]) : key;
  const groupIcon = (key: string) =>
    group === "status" ? (
      <span className={cn("size-2 shrink-0 rounded-full", GROUP_DOT[key as PullGroup])} />
    ) : (
      <BookOpen className="size-3.5 shrink-0 text-muted-foreground" />
    );

  return (
    // The rows stay list items (aria-current marks the open one) rather than
    // listbox options with aria-selected: an option may not hold the row's
    // checkbox and issue link.
    <div
      ref={listRef}
      role="group"
      tabIndex={0}
      aria-label={t(($) => $.page.title)}
      onKeyDown={onKeyDown}
      className="outline-none"
    >
      {groups.map((g) => {
        const open = !collapsed.has(g.key);
        return (
          <section key={g.key || "all"}>
            {group !== "none" && (
              <GroupHeader
                label={groupLabel(g.key)}
                count={g.rows.length}
                icon={groupIcon(g.key)}
                open={open}
                onToggle={() =>
                  setCollapsed((current) => {
                    const next = new Set(current);
                    if (next.has(g.key)) next.delete(g.key);
                    else next.add(g.key);
                    return next;
                  })
                }
              />
            )}
            {open && (
              <ul role="list">
                {g.rows.map((pr) => {
                  const key = prKey(pr);
                  return (
                    <PullRow
                      key={key}
                      pr={pr}
                      prKey={key}
                      viewer={viewer}
                      view={view}
                      now={now}
                      checked={checked.has(key)}
                      current={selectedKey === key}
                      onRowClick={onRowClick}
                      onCheck={toggle}
                      onMenu={onMenu}
                    />
                  );
                })}
              </ul>
            )}
          </section>
        );
      })}
      <KeyHints />
      <PullRowMenu
        open={rowMenu.menu.open}
        anchor={rowMenu.anchor}
        onOpenChange={rowMenu.onOpenChange}
        row={menuRow}
        targets={menuTargets}
        viewer={viewer}
        actions={actions}
        onShowRepo={onShowRepo}
        onShowAuthor={onShowAuthor}
        onSelectAuthor={(author) => {
          const keys = rows
            .filter((pr) => pr.author?.toLowerCase() === author.toLowerCase())
            .map(prKey);
          if (keys.length) onCheck(keys, true, keys[keys.length - 1]!);
        }}
      />
    </div>
  );
}
