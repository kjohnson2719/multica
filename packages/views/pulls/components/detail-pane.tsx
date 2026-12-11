"use client";

import { useId, useState, type ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { toast } from "sonner";
import {
  Bell,
  Bot,
  CircleCheck,
  CircleDot,
  ExternalLink,
  GitBranch,
  GitMerge,
  Hash,
  Link,
  Plus,
  Terminal,
  UserPlus,
  X,
} from "@multica/ui/icons";
import { Avatar, AvatarBadge, AvatarFallback } from "@multica/ui/components/ui/avatar";
import { Button } from "@multica/ui/components/ui/button";
import { IconButton } from "@multica/ui/components/common/icon-button";
import { Tooltip, TooltipContent, TooltipTrigger } from "@multica/ui/components/ui/tooltip";
import { cn } from "@multica/ui/lib/utils";
import {
  ApiError,
  DuplicateIssueErrorBodySchema,
  errorCode,
  parseWithFallback,
  type DuplicateIssueErrorBody,
} from "@multica/core/api";
import { isAgentRuntimeBound } from "@multica/core/agents";
import { useWorkspaceId } from "@multica/core/hooks";
import { issueRouteRef, useWorkspacePaths } from "@multica/core/paths";
import { canAssignAgentToIssue, useCurrentMember } from "@multica/core/permissions";
import { conflicted, failing, isReady, needsYou } from "@multica/core/pulls/logic";
import {
  useCreateIssueFromPull,
  useHandOffPull,
  useLinkPullIssue,
} from "@multica/core/pulls/mutations";
import { agentListOptions } from "@multica/core/workspace/queries";
import type { PullItem, PullsHandoffKind } from "@multica/core/types";
import { ActorAvatar } from "../../common/actor-avatar";
import { matchesPinyin } from "../../editor/extensions/pinyin-match";
import { useT, useTimeAgo } from "../../i18n";
import { PickerEmpty, PickerItem, PropertyPicker } from "../../issues/components/pickers/property-picker";
import { IssuePickerModal } from "../../modals/issue-picker-modal";
import { AppLink, useNavigation } from "../../navigation";
import { usePullActions } from "../use-pull-actions";
import { CiState, DOT_CLASS, Pill, REVIEWER_TONE, ReviewState, reviewersOf } from "./pull-row";

const NO_IDS: string[] = [];
/** Two letters for an avatar: a login's, or a team's after its org. */
const initials = (name: string) => {
  const start = name.lastIndexOf("/") + 1;
  return name.slice(start, start + 2).toUpperCase();
};

const same = (a: string | null, b: string | null) =>
  !!a && !!b && a.toLowerCase() === b.toLowerCase();

/** The hand-offs a PR's state calls for; a PR with nothing wrong gets a first-pass review. */
function handoffKinds(pr: PullItem): PullsHandoffKind[] {
  const kinds: PullsHandoffKind[] = [];
  if (failing(pr)) kinds.push("fix_checks");
  if (pr.review_decision === "CHANGES_REQUESTED") kinds.push("address_review");
  if (conflicted(pr)) kinds.push("resolve_conflicts");
  return kinds.length > 0 ? kinds : ["first_review"];
}

/** Success and failure toasts for the requests that create an issue. */
function useIssueToasts() {
  const { t } = useT("pulls");
  const router = useNavigation();
  const p = useWorkspacePaths();
  // Toasts render outside the navigation provider, so the link is an action
  // that pushes the route rather than an anchor.
  const viewAction = (issue: { id: string; identifier: string }) => ({
    label: t(($) => $.detail.view_issue),
    onClick: () => router.push(p.issueDetail(issueRouteRef(issue))),
  });
  return {
    succeeded(message: string, issue: { id: string; identifier: string }) {
      toast.success(message, { action: viewAction(issue) });
    },
    failed(error: Error, fallback: string, endpoint: string) {
      const code = errorCode(error);
      if (code === "active_duplicate_issue") {
        const duplicate = parseWithFallback<DuplicateIssueErrorBody | null>(
          error instanceof ApiError ? error.body : undefined,
          DuplicateIssueErrorBodySchema,
          null,
          { endpoint: `${endpoint} (active_duplicate_issue)` },
        );
        if (duplicate) {
          toast.error(
            t(($) => $.toasts.duplicate_issue, { identifier: duplicate.issue.identifier }),
            { action: viewAction(duplicate.issue) },
          );
        } else {
          toast.error(t(($) => $.toasts.duplicate_issue_unknown));
        }
      } else if (code === "repo_not_in_workspace") {
        toast.error(t(($) => $.detail.handoff_repo_missing));
      } else {
        toast.error(fallback);
      }
    },
  };
}

function Section({ title, action, children }: { title: string; action?: ReactNode; children: ReactNode }) {
  const id = useId();
  return (
    <section aria-labelledby={id} className="flex flex-col gap-1.5 border-t pt-3">
      <div className="flex min-h-6 items-center gap-2">
        <h3 id={id} className="flex-1 text-caption font-medium text-muted-foreground">
          {title}
        </h3>
        {action}
      </div>
      {children}
    </section>
  );
}

function ChecksLine({ pr, onOpen }: { pr: PullItem; onOpen: (url: string) => void }) {
  const { t } = useT("pulls");
  const [tone, label] = failing(pr)
    ? (["destructive", t(($) => $.detail.checks_failing)] as const)
    : pr.check_status === "PENDING" || pr.check_status === "EXPECTED"
      ? (["info", t(($) => $.detail.checks_running)] as const)
      : pr.check_status === "SUCCESS"
        ? (["success", t(($) => $.detail.checks_passing)] as const)
        : ([null, null] as const);
  if (!tone) {
    return <p className="text-caption text-muted-foreground">{t(($) => $.detail.checks_none)}</p>;
  }
  return (
    <button
      type="button"
      onClick={() => onOpen(`${pr.url}/checks`)}
      className="flex items-center gap-2 self-start rounded-sm text-body hover:underline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
    >
      <span className={cn("size-2 shrink-0 rounded-full", DOT_CLASS[tone])} />
      {label}
      <ExternalLink className="size-3 text-muted-foreground" />
    </button>
  );
}

function ReviewerRows({ pr }: { pr: PullItem }) {
  const { t } = useT("pulls");
  const timeAgo = useTimeAgo();
  const reviewers = reviewersOf(pr);
  const teams = pr.review_requests.flatMap((request) =>
    !request.login && request.team ? [request.team] : [],
  );
  if (reviewers.length === 0 && teams.length === 0) {
    return <p className="text-caption text-muted-foreground">{t(($) => $.detail.no_reviewers)}</p>;
  }
  const stateOf = ({ state, at }: (typeof reviewers)[number]) => {
    const time = at ? timeAgo(at) : "";
    switch (state) {
      case "APPROVED":
        return t(($) => $.detail.review_approved, { time });
      case "CHANGES_REQUESTED":
        return t(($) => $.detail.review_changes, { time });
      case "COMMENTED":
        return t(($) => $.detail.review_commented, { time });
      default:
        return t(($) => $.detail.review_requested);
    }
  };
  return (
    <ul className="flex flex-col gap-1">
      {reviewers.map((reviewer) => (
        <li key={reviewer.login} className="flex items-center gap-2 text-body">
          <Avatar size="sm" className="size-5">
            <AvatarFallback className="text-micro">
              {initials(reviewer.login)}
            </AvatarFallback>
            <AvatarBadge className={DOT_CLASS[REVIEWER_TONE[reviewer.state]]} />
          </Avatar>
          <span className="min-w-0 flex-1 truncate">{reviewer.login}</span>
          <span className="shrink-0 text-caption text-muted-foreground">{stateOf(reviewer)}</span>
        </li>
      ))}
      {teams.map((team) => (
        <li key={team} className="flex items-center gap-2 text-body">
          <Avatar size="sm" className="size-5">
            <AvatarFallback className="text-micro">{initials(team)}</AvatarFallback>
          </Avatar>
          <span className="min-w-0 flex-1 truncate">{team}</span>
          <span className="shrink-0 text-caption text-muted-foreground">
            {t(($) => $.detail.review_requested)}
          </span>
        </li>
      ))}
    </ul>
  );
}

/** The agents this viewer may hand work to: the assignee picker's rule. */
function AgentOptions({ filter, onPick }: { filter: string; onPick: (agentId: string) => void }) {
  const wsId = useWorkspaceId();
  const { userId, role } = useCurrentMember(wsId);
  const { data: agents, isLoading } = useQuery(agentListOptions(wsId));
  if (isLoading) return null;
  const query = filter.trim().toLowerCase();
  const eligible = (agents ?? []).filter(
    (agent) =>
      !agent.archived_at &&
      isAgentRuntimeBound(agent) &&
      canAssignAgentToIssue(agent, { userId, role }).allowed &&
      (!query || agent.name.toLowerCase().includes(query) || matchesPinyin(agent.name, query)),
  );
  if (eligible.length === 0) return <PickerEmpty />;
  return (
    <>
      {eligible.map((agent) => (
        <PickerItem key={agent.id} selected={false} onClick={() => onPick(agent.id)}>
          <ActorAvatar actorType="agent" actorId={agent.id} size="sm" showStatusDot />
          <span className="truncate">{agent.name}</span>
        </PickerItem>
      ))}
    </>
  );
}

const HANDOFF_CLASS = "w-full justify-start";

/** One hand-off: a button that opens the agent picker, or a disabled button with its reason. */
function HandoffButton({
  label,
  blockedReason,
  pending,
  onPick,
}: {
  label: string;
  blockedReason: string | null;
  pending: boolean;
  onPick: (agentId: string) => void;
}) {
  const { t } = useT("pulls");
  const reasonId = useId();
  const [open, setOpen] = useState(false);
  const [filter, setFilter] = useState("");
  const content = (
    <>
      <Bot />
      {label}
    </>
  );
  if (blockedReason) {
    // A natively disabled button takes no hover or focus, so it stays
    // focusable and aria-disabled to show why.
    return (
      <Tooltip>
        <TooltipTrigger
          render={
            <Button
              variant="outline"
              size="sm"
              disabled
              focusableWhenDisabled
              aria-label={label}
              aria-describedby={reasonId}
              className={cn(HANDOFF_CLASS, "aria-disabled:cursor-not-allowed aria-disabled:opacity-50")}
            />
          }
        >
          {content}
          <span id={reasonId} className="sr-only">
            {blockedReason}
          </span>
        </TooltipTrigger>
        <TooltipContent side="top">{blockedReason}</TooltipContent>
      </Tooltip>
    );
  }
  return (
    <PropertyPicker
      open={open}
      onOpenChange={(next) => {
        setOpen(next);
        if (!next) setFilter("");
      }}
      width="w-64"
      align="start"
      searchable
      searchPlaceholder={t(($) => $.detail.agent_search)}
      onSearchChange={setFilter}
      triggerRender={<Button variant="outline" size="sm" disabled={pending} className={HANDOFF_CLASS} />}
      trigger={content}
    >
      {open ? (
        <AgentOptions
          filter={filter}
          onPick={(agentId) => {
            setOpen(false);
            setFilter("");
            onPick(agentId);
          }}
        />
      ) : null}
    </PropertyPicker>
  );
}

/**
 * The selected PR beside the list: its state, the GitHub links for what to do
 * next, linked issues and agent hand-offs. Nothing here writes to GitHub; the
 * GitHub actions open the PR's page there.
 */
export function DetailPane({
  pr,
  viewer,
  onClose,
}: {
  pr: PullItem;
  viewer: string | null;
  onClose: () => void;
}) {
  const { t } = useT("pulls");
  const timeAgo = useTimeAgo();
  const p = useWorkspacePaths();
  const actions = usePullActions();
  const issueToasts = useIssueToasts();
  const [linking, setLinking] = useState(false);

  const openUrl = (url: string) => actions.open([{ ...pr, url }]);
  const target = { repo: pr.repo, number: pr.number };

  const link = useLinkPullIssue({
    onSuccess: () => toast.success(t(($) => $.toasts.issue_linked)),
    onError: () => toast.error(t(($) => $.toasts.link_failed)),
  });
  const create = useCreateIssueFromPull({
    onSuccess: (issue) =>
      issueToasts.succeeded(t(($) => $.toasts.issue_created, { identifier: issue.identifier }), issue),
    onError: (error) =>
      issueToasts.failed(
        error,
        t(($) => $.toasts.create_failed),
        "POST /api/pull-requests/:owner/:repo/:number/issue",
      ),
  });
  const handOff = useHandOffPull({
    onSuccess: ({ issue }) =>
      issueToasts.succeeded(t(($) => $.toasts.handed_off, { identifier: issue.identifier }), issue),
    onError: (error) =>
      issueToasts.failed(
        error,
        t(($) => $.toasts.handoff_failed),
        "POST /api/pull-requests/:owner/:repo/:number/handoff",
      ),
  });

  const reason = needsYou(pr, viewer);
  const handoffOpen = pr.state === "open" || pr.state === "draft";
  const handoffLabels: Record<PullsHandoffKind, string> = {
    fix_checks: t(($) => $.detail.handoff_fix_checks),
    address_review: t(($) => $.detail.handoff_address_review),
    resolve_conflicts: t(($) => $.detail.handoff_resolve_conflicts),
    first_review: t(($) => $.detail.handoff_first_review),
  };

  return (
    <aside
      aria-label={pr.title}
      className="flex w-[340px] shrink-0 flex-col gap-3 overflow-y-auto border-l p-4"
    >
      <div className="flex items-center gap-2">
        <span className="min-w-0 flex-1 truncate font-mono text-caption text-muted-foreground">
          {`${pr.repo} #${pr.number}`}
        </span>
        <IconButton
          label={t(($) => $.page.close_details)}
          size="icon-xs"
          className="text-muted-foreground"
          onClick={onClose}
        >
          <X />
        </IconButton>
      </div>
      <h2 className="text-body font-medium">{pr.title}</h2>
      {pr.head && (
        <p className="flex min-w-0 items-center gap-1.5 text-caption text-muted-foreground">
          <GitBranch className="size-3 shrink-0" />
          <span className="min-w-0 truncate">
            <span className="font-mono text-foreground">{pr.head}</span>
            {pr.base && ` → ${pr.base}`}
          </span>
        </p>
      )}
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1.5">
        <ReviewState pr={pr} />
        <CiState pr={pr} />
        {conflicted(pr) && (
          <Pill className="bg-destructive/10 text-destructive">{t(($) => $.row.conflicts)}</Pill>
        )}
        {pr.agent_name !== null && (
          <Pill className="bg-muted text-muted-foreground">
            <Bot className="size-3" />
            {pr.agent_name || t(($) => $.row.agent)}
          </Pill>
        )}
      </div>
      {reason && (
        <p className="flex items-start gap-2 rounded-md bg-brand/10 px-2.5 py-2 text-caption">
          <Bell className="mt-0.5 size-3.5 shrink-0 text-brand" />
          <span>
            <span className="font-medium">{t(($) => $.detail.why)}</span>{" "}
            {t(($) => $.detail.reasons[reason])}
          </span>
        </p>
      )}
      <div className="flex flex-col gap-1.5">
        <Button size="sm" onClick={() => actions.open([pr])}>
          <ExternalLink />
          {t(($) => $.actions.open)}
        </Button>
        {pr.draft && same(pr.author, viewer) && (
          <Button variant="outline" size="sm" onClick={() => actions.open([pr])}>
            <CircleCheck />
            {t(($) => $.actions.ready_on_github)}
          </Button>
        )}
        {isReady(pr) && (
          <Button variant="outline" size="sm" onClick={() => openUrl(`${pr.url}#partial-pull-merging`)}>
            <GitMerge />
            {t(($) => $.detail.merge_on_github)}
          </Button>
        )}
      </div>

      <Section title={t(($) => $.detail.checks)}>
        <ChecksLine pr={pr} onOpen={openUrl} />
      </Section>

      <Section
        title={t(($) => $.detail.reviewers)}
        action={
          <Button variant="ghost" size="xs" onClick={() => actions.open([pr])}>
            <UserPlus />
            {t(($) => $.detail.request_on_github)}
          </Button>
        }
      >
        <ReviewerRows pr={pr} />
      </Section>

      <Section title={t(($) => $.detail.linked_issues)}>
        {pr.linked_issues.length > 0 ? (
          <ul className="flex flex-col gap-1">
            {pr.linked_issues.map((issue) => (
              <li key={issue.id}>
                <AppLink
                  href={p.issueDetail(issueRouteRef(issue))}
                  className="flex min-w-0 items-center gap-2 rounded-sm px-1 py-0.5 text-body hover:bg-surface-selected"
                >
                  <CircleDot className="size-3.5 shrink-0 text-muted-foreground" />
                  <span className="shrink-0 text-muted-foreground">{issue.identifier}</span>
                  <span className="min-w-0 truncate">{issue.title}</span>
                </AppLink>
              </li>
            ))}
          </ul>
        ) : (
          <div className="flex flex-col gap-1.5">
            <Button
              variant="outline"
              size="sm"
              className="justify-start"
              disabled={link.isPending}
              onClick={() => setLinking(true)}
            >
              <Link />
              {t(($) => $.detail.link_issue)}
            </Button>
            <Button
              variant="outline"
              size="sm"
              className="justify-start"
              disabled={create.isPending}
              onClick={() => create.mutate(target)}
            >
              <Plus />
              {t(($) => $.detail.create_issue)}
            </Button>
            <IssuePickerModal
              open={linking}
              onOpenChange={setLinking}
              title={t(($) => $.detail.link_issue)}
              description={t(($) => $.detail.link_issue_description)}
              excludeIds={NO_IDS}
              onSelect={(issue) => link.mutate({ ...target, issueId: issue.id })}
            />
          </div>
        )}
      </Section>

      {handoffOpen && (
        <Section title={t(($) => $.detail.handoff)}>
          <div className="flex flex-col gap-1.5">
            {handoffKinds(pr).map((kind) => (
              <HandoffButton
                key={kind}
                label={handoffLabels[kind]}
                blockedReason={pr.repo_in_workspace ? null : t(($) => $.detail.handoff_repo_missing)}
                pending={handOff.isPending}
                onPick={(agentId) => handOff.mutate({ ...target, kind, agentId })}
              />
            ))}
          </div>
        </Section>
      )}

      <Section title={t(($) => $.detail.copy)}>
        <div className="grid grid-cols-2 gap-1.5">
          <Button variant="outline" size="sm" className="justify-start" onClick={() => actions.copyLinks([pr])}>
            <Link />
            {t(($) => $.detail.copy_link)}
          </Button>
          <Button variant="outline" size="sm" className="justify-start" onClick={() => actions.copySlackLinks([pr])}>
            <Hash />
            {t(($) => $.detail.copy_slack)}
          </Button>
          <Button
            variant="outline"
            size="sm"
            className="justify-start"
            disabled={!pr.head}
            onClick={() => actions.copyBranches([pr])}
          >
            <GitBranch />
            {t(($) => $.detail.copy_branch)}
          </Button>
          <Button variant="outline" size="sm" className="justify-start" onClick={() => actions.copyCheckout(pr)}>
            <Terminal />
            {t(($) => $.detail.copy_checkout)}
          </Button>
        </div>
      </Section>

      <p className="border-t pt-3 text-caption text-muted-foreground">
        {pr.created_at &&
          (pr.author
            ? t(($) => $.detail.opened_by, { time: timeAgo(pr.created_at), author: pr.author })
            : t(($) => $.detail.opened, { time: timeAgo(pr.created_at) }))}
        {pr.created_at && " · "}
        {t(($) => $.detail.files, { count: pr.changed_files })}
        {" · "}
        <span className="text-success">+{pr.additions}</span>{" "}
        <span className="text-destructive">−{pr.deletions}</span>
      </p>
    </aside>
  );
}
