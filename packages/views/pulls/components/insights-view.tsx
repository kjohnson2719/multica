"use client";

import { useMemo, type ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { AlertCircle, ArrowDown, ArrowUp } from "@multica/ui/icons";
import { cn } from "@multica/ui/lib/utils";
import { Button } from "@multica/ui/components/ui/button";
import { Skeleton } from "@multica/ui/components/ui/skeleton";
import { ageBuckets, byAuthor, reviewLoad } from "@multica/core/pulls/logic";
import { pullsInsightsOptions, pullsListOptions } from "@multica/core/pulls/queries";
import type { PullItem, PullsInsightsHeadline, PullsInsightsWeek } from "@multica/core/types";
import { useLocale, useT } from "../../i18n";
import { CollectionPageState } from "../../layout/collection-page";
import { PAGE_GUTTER } from "../../layout/page-header";
import { useCompactDuration } from "./pull-row";
import { AgeChart, HBarChart, type BarRow } from "./insights-bars";
import { ChartCard, FlowChart, ReviewChart, type WeekPoint } from "./insights-charts";

const EMPTY_ITEMS: PullItem[] = [];

/** No week has any activity yet: the sync hasn't collected history. */
const noHistory = (weeks: PullsInsightsWeek[]) =>
  weeks.every((w) => w.opened === 0 && w.merged === 0 && w.median_first_review_hours === null);

function Tile({ label, value, children }: { label: string; value: ReactNode; children?: ReactNode }) {
  return (
    <div data-slot="insights-tile" className="grid content-start gap-0.5 rounded-lg border bg-card px-4 py-3">
      <span className="text-caption text-muted-foreground">{label}</span>
      <span className="text-title font-semibold tabular-nums">{value}</span>
      {children && <span className="text-caption text-muted-foreground">{children}</span>}
    </div>
  );
}

/**
 * The change from last week. `lowerIsBetter` decides which direction reads as
 * good; the arrow names both the direction and the verdict, and the colour
 * only repeats it.
 */
function Delta({
  now,
  before,
  format,
  lowerIsBetter,
}: {
  now: number;
  before: number;
  format: (value: number) => string;
  lowerIsBetter: boolean;
}) {
  const { t } = useT("pulls");
  // Compare the values as shown (one decimal), so equal-looking numbers read as equal.
  const tenth = (value: number) => Math.round(value * 10);
  const diff = (tenth(now) - tenth(before)) / 10;
  if (diff === 0) return <>{t(($) => $.insights.same)}</>;
  const up = diff > 0;
  const good = lowerIsBetter ? !up : up;
  const Arrow = up ? ArrowUp : ArrowDown;
  const verdict = up
    ? good
      ? t(($) => $.insights.up_better)
      : t(($) => $.insights.up_worse)
    : good
      ? t(($) => $.insights.down_better)
      : t(($) => $.insights.down_worse);
  return (
    <span className={cn("inline-flex items-center gap-1", good ? "text-success" : "text-destructive")}>
      <Arrow role="img" aria-label={verdict} className="size-3 shrink-0" />
      <span>{t(($) => $.insights.delta, { value: format(Math.abs(diff)) })}</span>
    </span>
  );
}

function Headline({
  headline,
  oldestMs,
  hours,
}: {
  headline: PullsInsightsHeadline;
  oldestMs: number | null;
  hours: (value: number) => string;
}) {
  const { t } = useT("pulls");
  const duration = useCompactDuration();
  const median = headline.median_first_review_hours;
  const prevMedian = headline.prev_median_first_review_hours;
  return (
    <section
      aria-label={t(($) => $.insights.headline)}
      className="grid grid-cols-2 gap-3 @3xl:col-span-2 @3xl:grid-cols-4"
    >
      <Tile label={t(($) => $.insights.open)} value={headline.open}>
        {headline.drafts > 0 && t(($) => $.insights.including_drafts, { count: headline.drafts })}
      </Tile>
      <Tile
        label={t(($) => $.insights.first_review)}
        value={median === null ? t(($) => $.insights.none) : hours(median)}
      >
        {median !== null && prevMedian !== null && (
          <Delta now={median} before={prevMedian} format={hours} lowerIsBetter />
        )}
      </Tile>
      <Tile label={t(($) => $.insights.merged_week)} value={headline.merged_this_week}>
        <Delta
          now={headline.merged_this_week}
          before={headline.merged_last_week}
          format={String}
          lowerIsBetter={false}
        />
      </Tile>
      <Tile label={t(($) => $.insights.over_week)} value={headline.open_over_week}>
        {oldestMs !== null && t(($) => $.insights.oldest, { age: duration(oldestMs) })}
      </Tile>
    </section>
  );
}

function InsightsSkeleton() {
  const { t } = useT("pulls");
  return (
    <div
      role="status"
      aria-busy="true"
      aria-label={t(($) => $.insights.loading)}
      className={cn("grid gap-4 py-4", PAGE_GUTTER)}
    >
      <div className="grid grid-cols-2 gap-3 @3xl:grid-cols-4">
        {Array.from({ length: 4 }, (_, i) => (
          <Skeleton key={i} className="h-20" />
        ))}
      </div>
      <Skeleton className="h-72" />
    </div>
  );
}

/**
 * The Insights view: headline numbers and weekly trends from the server, and
 * today's breakdowns from the open PRs in the list. Both follow the repo
 * scope; hidden repos are already left out of each.
 */
export function InsightsView({
  wsId,
  repo,
  onAuthor,
}: {
  wsId: string;
  repo: string | null;
  onAuthor: (login: string) => void;
}) {
  const { t } = useT("pulls");
  const locale = useLocale();
  const insights = useQuery(pullsInsightsOptions(wsId, repo ?? undefined));
  const list = useQuery(pullsListOptions(wsId));
  const items = list.data?.items ?? EMPTY_ITEMS;
  const viewer = list.data?.viewer_login ?? null;

  const hours = useMemo(() => {
    const number = new Intl.NumberFormat(locale, { maximumFractionDigits: 1 });
    return (value: number) => t(($) => $.insights.hours, { value: number.format(value) });
  }, [locale, t]);

  const derived = useMemo(() => {
    const now = Date.now();
    const scoped = repo ? items.filter((pr) => pr.repo === repo) : items;
    const created = scoped.flatMap((pr) => {
      const at = pr.created_at ? Date.parse(pr.created_at) : NaN;
      return Number.isNaN(at) ? [] : [at];
    });
    return {
      oldestMs: created.length ? now - Math.min(...created) : null,
      buckets: ageBuckets(scoped, now),
      authors: byAuthor(scoped),
      load: reviewLoad(scoped),
    };
  }, [items, repo]);

  const weeks = useMemo<WeekPoint[]>(() => {
    const date = new Intl.DateTimeFormat(locale, { month: "short", day: "numeric", timeZone: "UTC" });
    return (insights.data?.weeks ?? []).map((w) => ({
      label: date.format(new Date(w.week_start)),
      opened: w.opened,
      merged: w.merged,
      median:
        w.median_first_review_hours === null
          ? null
          : Math.round(w.median_first_review_hours * 10) / 10,
    }));
  }, [insights.data, locale]);

  const failed = (!insights.data && insights.isError) || (!list.data && list.isError);
  if (failed) {
    return (
      <CollectionPageState
        role="alert"
        tone="destructive"
        icon={AlertCircle}
        size="compact"
        title={t(($) => $.insights.load_failed)}
        actions={
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => {
              if (insights.isError) void insights.refetch();
              if (list.isError) void list.refetch();
            }}
          >
            {t(($) => $.page.retry)}
          </Button>
        }
      />
    );
  }
  if (!insights.data || !list.data) return <InsightsSkeleton />;

  const authorRows: BarRow[] = derived.authors.map((a) =>
    a.others
      ? { key: null, name: t(($) => $.insights.others), count: a.count }
      : {
          key: a.name,
          name: viewer && a.name.toLowerCase() === viewer.toLowerCase()
            ? t(($) => $.filters.you, { login: a.name })
            : a.name,
          count: a.count,
        },
  );
  const loadRows: BarRow[] = derived.load.map((r) => ({ key: null, name: r.name, count: r.count }));

  return (
    <div className="@container min-h-0 flex-1 overflow-y-auto">
      <div className={cn("grid grid-cols-1 gap-4 py-4 @3xl:grid-cols-2", PAGE_GUTTER)}>
        <Headline headline={insights.data.headline} oldestMs={derived.oldestMs} hours={hours} />
        {noHistory(insights.data.weeks) ? (
          <p
            role="status"
            className="rounded-lg border border-dashed bg-muted/20 p-6 text-center text-caption text-muted-foreground @3xl:col-span-2"
          >
            {t(($) => $.insights.no_history)}
          </p>
        ) : (
          <>
            <ChartCard wide title={t(($) => $.insights.flow_title)} sub={t(($) => $.insights.flow_sub)}>
              <FlowChart data={weeks} />
            </ChartCard>
            <ChartCard title={t(($) => $.insights.review_title)} sub={t(($) => $.insights.review_sub)}>
              <ReviewChart data={weeks} hours={hours} />
            </ChartCard>
          </>
        )}
        <ChartCard title={t(($) => $.insights.age_title)} sub={t(($) => $.insights.age_sub)}>
          <AgeChart counts={derived.buckets} />
        </ChartCard>
        <ChartCard title={t(($) => $.insights.authors_title)} sub={t(($) => $.insights.authors_sub)}>
          <HBarChart rows={authorRows} seriesLabel={t(($) => $.insights.open)} onSelect={onAuthor} />
        </ChartCard>
        <ChartCard title={t(($) => $.insights.load_title)} sub={t(($) => $.insights.load_sub)}>
          <HBarChart rows={loadRows} seriesLabel={t(($) => $.insights.waiting)} />
        </ChartCard>
      </div>
    </div>
  );
}
