"use client";

import { useId, useMemo, type ReactNode } from "react";
import { cn } from "@multica/ui/lib/utils";
import { Tooltip, TooltipContent, TooltipTrigger } from "@multica/ui/components/ui/tooltip";
import { bandStats, GROUP_ORDER, type PullGroup } from "@multica/core/pulls/logic";
import type { PullItem } from "@multica/core/types";
import { useT } from "../../i18n";
import { PAGE_GUTTER } from "../../layout/page-header";
import { useCompactDuration } from "./pull-row";
import { GROUP_DOT } from "./pulls-list";

const groupStatus = (group: PullGroup) => `group:${group}`;

function Mini({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="grid gap-px">
      <dt className="whitespace-nowrap text-caption text-muted-foreground">{label}</dt>
      <dd className="whitespace-nowrap text-title-sm font-semibold tabular-nums">{children}</dd>
    </div>
  );
}

/**
 * The status mix of the current view, before its status filter, above the
 * list. Each segment and legend item filters to its group; the active one
 * clears it. Colours always sit beside their group's name.
 */
export function ChartBand({
  rows,
  now,
  status,
  onStatus,
}: {
  rows: PullItem[];
  now: number;
  status: string | null;
  onStatus: (status: string | null) => void;
}) {
  const { t } = useT("pulls");
  const duration = useCompactDuration();
  const titleId = useId();
  const stats = useMemo(() => bandStats(rows, now), [rows, now]);
  if (rows.length === 0) return null;

  const groups = GROUP_ORDER.filter((group) => stats.byGroup[group] > 0).map((group) => {
    const count = stats.byGroup[group];
    const label = t(($) => $.groups[group]);
    const name = t(($) => $.band.group, { group: label, count });
    const share = t(($) => $.band.share, { percent: Math.round((count / rows.length) * 100) });
    return {
      group,
      count,
      label,
      name,
      segment: t(($) => $.band.segment, { name, share }),
      active: status === groupStatus(group),
    };
  });
  const toggle = (group: PullGroup, active: boolean) => onStatus(active ? null : groupStatus(group));
  const { oldest } = stats;

  return (
    <section
      aria-labelledby={titleId}
      className={cn(
        "grid shrink-0 grid-cols-[minmax(0,1fr)_auto] items-center gap-6 border-b py-3",
        PAGE_GUTTER,
      )}
    >
      <div className="grid min-w-0 gap-2">
        <div className="flex h-5 items-center justify-between gap-2 text-caption text-muted-foreground">
          <h2 id={titleId}>{t(($) => $.band.title, { count: rows.length })}</h2>
          {status && (
            <button
              type="button"
              className="rounded-sm px-1 hover:bg-muted hover:text-foreground focus-visible:outline-2 focus-visible:outline-ring"
              onClick={() => onStatus(null)}
            >
              {t(($) => $.band.show_all)}
            </button>
          )}
        </div>
        <div role="group" aria-label={t(($) => $.band.mix)} className="flex h-2.5 gap-0.5">
          {groups.map((g) => (
            <Tooltip key={g.group}>
              <TooltipTrigger
                render={
                  <button
                    type="button"
                    // The legend below is the keyboard path; segments are for the pointer.
                    tabIndex={-1}
                    aria-label={g.segment}
                    onClick={() => toggle(g.group, g.active)}
                    style={{ flexGrow: g.count }}
                    className={cn(
                      "h-full min-w-1 basis-0 cursor-pointer transition-opacity duration-150 ease-ui-out first:rounded-l-sm last:rounded-r-sm hover:opacity-80 motion-reduce:transition-none",
                      GROUP_DOT[g.group],
                      status && !g.active && "opacity-40",
                    )}
                  />
                }
              />
              <TooltipContent side="top">
                {g.segment}
              </TooltipContent>
            </Tooltip>
          ))}
        </div>
        <div role="group" aria-label={t(($) => $.band.legend)} className="flex flex-wrap gap-x-3 gap-y-1">
          {groups.map((g) => (
            <button
              key={g.group}
              type="button"
              aria-pressed={g.active}
              aria-label={g.name}
              onClick={() => toggle(g.group, g.active)}
              className="-ml-1 inline-flex h-6 items-center gap-1.5 rounded-sm px-1 text-caption text-muted-foreground hover:bg-muted hover:text-foreground focus-visible:outline-2 focus-visible:outline-ring aria-pressed:bg-muted aria-pressed:font-medium aria-pressed:text-foreground"
            >
              <span className={cn("size-2 shrink-0 rounded-full", GROUP_DOT[g.group])} />
              {g.label}
              <span className="font-semibold tabular-nums text-foreground">{g.count}</span>
            </button>
          ))}
        </div>
      </div>
      <dl className="flex gap-6">
        {stats.medianAgeMs !== null && (
          <Mini label={t(($) => $.band.median_age)}>{duration(stats.medianAgeMs)}</Mini>
        )}
        {oldest?.created_at && (
          <Mini label={t(($) => $.band.oldest)}>
            {duration(now - Date.parse(oldest.created_at))}
            <small className="ml-1 text-caption font-normal text-muted-foreground">
              {t(($) => $.band.pr_ref, { repo: oldest.repo, number: oldest.number })}
            </small>
          </Mini>
        )}
        <Mini label={t(($) => $.band.no_review)}>{stats.noReviewAfterDay}</Mini>
      </dl>
    </section>
  );
}
