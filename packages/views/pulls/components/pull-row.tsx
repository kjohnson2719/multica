"use client";

import { memo, type MouseEvent } from "react";
import { Bot, CircleDot, GitPullRequest, GitPullRequestDraft } from "@multica/ui/icons";
import { cn } from "@multica/ui/lib/utils";
import { Avatar, AvatarBadge, AvatarFallback } from "@multica/ui/components/ui/avatar";
import { Checkbox } from "@multica/ui/components/ui/checkbox";
import { issueRouteRef, useWorkspacePaths } from "@multica/core/paths";
import { conflicted, failing, needsYou } from "@multica/core/pulls/logic";
import type { PullItem } from "@multica/core/types";
import { useT, useTimeAgo } from "../../i18n";
import { AppLink } from "../../navigation";
import { PEEKED_ROW_CLASS } from "../../issues/surface/peek-context";

const DAY_MS = 86_400_000;
const OLD_DAYS = 7;
const MAX_REVIEWERS = 4;

const stop = (event: MouseEvent) => event.stopPropagation();

/** Compact ages for the list's narrow columns: 5m, 3h, 6d, 3w. */
export function useCompactAge() {
  const duration = useCompactDuration();
  return (iso: string | null, now: number): string => {
    const at = iso ? Date.parse(iso) : NaN;
    return Number.isNaN(at) ? "" : duration(now - at);
  };
}

/** A span of milliseconds in the same compact form as useCompactAge. */
export function useCompactDuration() {
  const { t } = useT("pulls");
  return (ms: number): string => {
    const minutes = Math.max(1, Math.floor(ms / 60_000));
    if (minutes < 60) return t(($) => $.age.minutes, { count: minutes });
    const hours = Math.floor(minutes / 60);
    if (hours < 24) return t(($) => $.age.hours, { count: hours });
    const days = Math.floor(hours / 24);
    if (days < 14) return t(($) => $.age.days, { count: days });
    return t(($) => $.age.weeks, { count: Math.floor(days / 7) });
  };
}

type Tone = "success" | "destructive" | "warning" | "info" | "muted";
export const DOT_CLASS: Record<Tone, string> = {
  success: "bg-success",
  destructive: "bg-destructive",
  warning: "bg-warning",
  info: "bg-info",
  muted: "bg-muted-foreground/50",
};

function StateDot({ tone, label }: { tone: Tone | null; label: string }) {
  return (
    <span className="flex min-w-0 items-center gap-1.5 text-caption text-muted-foreground">
      {tone && <span className={cn("size-1.5 shrink-0 rounded-full", DOT_CLASS[tone])} />}
      <span className="truncate">{label}</span>
    </span>
  );
}

export function ReviewState({ pr }: { pr: PullItem }) {
  const { t } = useT("pulls");
  if (pr.draft) return <StateDot tone={null} label={t(($) => $.row.draft)} />;
  if (pr.review_decision === "APPROVED") {
    return <StateDot tone="success" label={t(($) => $.row.review_approved)} />;
  }
  if (pr.review_decision === "CHANGES_REQUESTED") {
    return <StateDot tone="destructive" label={t(($) => $.row.review_changes)} />;
  }
  return <StateDot tone="warning" label={t(($) => $.row.review_awaiting)} />;
}

export function CiState({ pr }: { pr: PullItem }) {
  const { t } = useT("pulls");
  if (pr.check_status === "SUCCESS") {
    return <StateDot tone="success" label={t(($) => $.row.ci_passing)} />;
  }
  if (failing(pr)) return <StateDot tone="destructive" label={t(($) => $.row.ci_failing)} />;
  if (pr.check_status === "PENDING" || pr.check_status === "EXPECTED") {
    return <StateDot tone="info" label={t(($) => $.row.ci_running)} />;
  }
  return <StateDot tone="muted" label={t(($) => $.row.ci_none)} />;
}

interface Reviewer {
  login: string;
  state: "APPROVED" | "CHANGES_REQUESTED" | "COMMENTED" | "PENDING";
  /** When the latest review was submitted; absent for a pending request. */
  at?: string;
}

/** Each reviewer's latest review, then pending requests from people who have not reviewed yet. */
export function reviewersOf(pr: PullItem): Reviewer[] {
  const latest = new Map<string, Reviewer>();
  const ordered = [...pr.reviews].sort((a, b) => a.submitted_at.localeCompare(b.submitted_at));
  for (const review of ordered) {
    const state =
      review.state === "APPROVED" || review.state === "CHANGES_REQUESTED"
        ? review.state
        : "COMMENTED";
    latest.set(review.login.toLowerCase(), { login: review.login, state, at: review.submitted_at });
  }
  const pending = pr.review_requests.flatMap((request) =>
    request.login && !latest.has(request.login.toLowerCase())
      ? [{ login: request.login, state: "PENDING" as const }]
      : [],
  );
  return [...latest.values(), ...pending];
}

export const REVIEWER_TONE: Record<Reviewer["state"], Tone> = {
  APPROVED: "success",
  CHANGES_REQUESTED: "destructive",
  COMMENTED: "muted",
  PENDING: "warning",
};

function Reviewers({ pr }: { pr: PullItem }) {
  const { t } = useT("pulls");
  const reviewers = reviewersOf(pr).slice(0, MAX_REVIEWERS);
  const labelOf = ({ login, state }: Reviewer) =>
    state === "APPROVED"
      ? t(($) => $.row.reviewer_approved, { login })
      : state === "CHANGES_REQUESTED"
        ? t(($) => $.row.reviewer_changes, { login })
        : state === "COMMENTED"
          ? t(($) => $.row.reviewer_commented, { login })
          : t(($) => $.row.reviewer_requested, { login });
  return (
    <span className="flex items-center -space-x-1">
      {reviewers.map((reviewer) => (
        <Avatar
          key={reviewer.login}
          size="sm"
          title={labelOf(reviewer)}
          aria-label={labelOf(reviewer)}
          className="size-5 ring-2 ring-background"
        >
          <AvatarFallback className="text-micro">
            {reviewer.login.slice(0, 2).toUpperCase()}
          </AvatarFallback>
          <AvatarBadge className={DOT_CLASS[REVIEWER_TONE[reviewer.state]]} />
        </Avatar>
      ))}
    </span>
  );
}

export function Pill({ className, children }: { className?: string; children: React.ReactNode }) {
  return (
    <span
      className={cn(
        "inline-flex shrink-0 items-center gap-1 rounded-sm px-1.5 py-0.5 text-micro font-medium",
        className,
      )}
    >
      {children}
    </span>
  );
}

export interface PullRowProps {
  pr: PullItem;
  prKey: string;
  viewer: string | null;
  view: string;
  now: number;
  checked: boolean;
  current: boolean;
  onRowClick: (key: string, event: MouseEvent) => void;
  onCheck: (key: string, shift: boolean) => void;
  onMenu: (key: string, event: MouseEvent) => void;
}

/** One PR at the issue list's row density. */
export const PullRow = memo(function PullRow({
  pr,
  prKey,
  viewer,
  view,
  now,
  checked,
  current,
  onRowClick,
  onCheck,
  onMenu,
}: PullRowProps) {
  const { t } = useT("pulls");
  const p = useWorkspacePaths();
  const timeAgo = useTimeAgo();
  const age = useCompactAge();
  const issue = pr.linked_issues[0];
  const created = pr.created_at ? Date.parse(pr.created_at) : NaN;
  const old = !Number.isNaN(created) && now - created >= OLD_DAYS * DAY_MS;
  const showNeedsYou = view !== "needs" && needsYou(pr, viewer) !== null;
  const shortRepo = pr.repo.slice(pr.repo.lastIndexOf("/") + 1);

  return (
    <li
      data-pull-key={prKey}
      aria-current={current ? "true" : undefined}
      data-peeked={current ? "" : undefined}
      data-checked={checked ? "" : undefined}
      onMouseDown={(event) => {
        // Shift-click selects a range; keep it from selecting text too.
        if (event.shiftKey) event.preventDefault();
      }}
      onClick={(event) => onRowClick(prKey, event)}
      onContextMenu={(event) => onMenu(prKey, event)}
      className={cn(
        "group/row relative isolate flex h-[var(--issue-row-height)] cursor-default items-center gap-2 px-[var(--issue-row-padding-x,1rem)] text-body transition-[background-color] duration-150 ease-ui-out motion-reduce:transition-none",
        checked ? "bg-issue-row-selected" : "hover:bg-issue-row-hover",
        PEEKED_ROW_CLASS,
      )}
    >
      <span className="relative z-10 flex size-4 shrink-0 items-center justify-center" onClick={stop}>
        <Checkbox
          checked={checked}
          onClick={(event) => onCheck(prKey, event.shiftKey)}
          aria-label={t(($) => $.row.select, { title: pr.title })}
          className={cn(
            "cursor-pointer border-foreground/20 bg-background after:-inset-x-1.5 after:-inset-y-2 dark:border-input dark:bg-input/30",
            checked
              ? "opacity-100"
              : "opacity-0 group-hover/row:opacity-100 group-data-[peeked]/row:opacity-100 focus-visible:opacity-100",
          )}
        />
      </span>
      <span
        title={pr.draft ? t(($) => $.row.draft) : t(($) => $.row.open)}
        className={cn("shrink-0", pr.draft ? "text-muted-foreground" : "text-pr-open dark:text-pr-open-dark")}
      >
        {pr.draft ? <GitPullRequestDraft className="size-3.5" /> : <GitPullRequest className="size-3.5" />}
      </span>
      <span
        title={pr.repo}
        className="w-24 shrink-0 truncate font-mono text-caption tabular-nums text-muted-foreground"
      >
        {`${shortRepo} #${pr.number}`}
      </span>
      <span className="flex min-w-0 flex-1 items-center gap-1.5">
        <button
          type="button"
          title={pr.title}
          data-testid="pull-title"
          className="min-w-0 truncate text-left outline-none after:absolute after:inset-0 focus-visible:after:outline-2 focus-visible:after:-outline-offset-2 focus-visible:after:outline-solid focus-visible:after:outline-ring"
        >
          {pr.title}
        </button>
        {conflicted(pr) && (
          <Pill className="bg-destructive/10 text-destructive">{t(($) => $.row.conflicts)}</Pill>
        )}
        {pr.agent_name !== null && (
          <Pill className="bg-muted text-muted-foreground">
            <Bot className="size-3" />
            {pr.agent_name || t(($) => $.row.agent)}
          </Pill>
        )}
        {showNeedsYou && <Pill className="bg-brand/10 text-brand">{t(($) => $.row.needs_you)}</Pill>}
      </span>
      <span className="hidden w-20 shrink-0 @2xl:flex">
        {issue ? (
          <AppLink
            href={p.issueDetail(issueRouteRef(issue))}
            title={issue.title}
            onClick={stop}
            className="relative z-10 inline-flex max-w-full items-center gap-1 rounded-sm px-1 text-caption text-muted-foreground hover:bg-surface-selected hover:text-foreground"
          >
            <CircleDot className="size-3 shrink-0" />
            <span className="truncate">{issue.identifier}</span>
          </AppLink>
        ) : (
          <span className="px-1 text-caption text-faint-foreground">{t(($) => $.row.no_issue)}</span>
        )}
      </span>
      <span className="hidden w-[68px] shrink-0 @4xl:flex">
        <Reviewers pr={pr} />
      </span>
      <span className="hidden w-[88px] shrink-0 @3xl:flex">
        <ReviewState pr={pr} />
      </span>
      <span className="hidden w-[76px] shrink-0 @3xl:flex">
        <CiState pr={pr} />
      </span>
      <span
        title={t(($) => $.row.files, { count: pr.changed_files })}
        className="hidden w-20 shrink-0 justify-end gap-1 text-caption tabular-nums @xl:flex"
      >
        <span className="text-success">+{pr.additions}</span>
        <span className="text-destructive">−{pr.deletions}</span>
      </span>
      <span
        title={pr.created_at ? t(($) => $.row.opened, { time: timeAgo(pr.created_at) }) : undefined}
        className={cn(
          "w-9 shrink-0 text-right text-caption tabular-nums",
          old ? "text-warning" : "text-muted-foreground",
        )}
      >
        {age(pr.created_at, now)}
      </span>
      <span
        title={pr.updated_at ? t(($) => $.row.updated, { time: timeAgo(pr.updated_at) }) : undefined}
        className="w-9 shrink-0 text-right text-caption tabular-nums text-muted-foreground"
      >
        {age(pr.updated_at, now)}
      </span>
    </li>
  );
});
