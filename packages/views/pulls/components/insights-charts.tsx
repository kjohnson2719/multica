"use client";

import { useId, type ReactNode } from "react";
import {
  Area,
  AreaChart,
  CartesianGrid,
  Line,
  LineChart,
  XAxis,
  YAxis,
  type LabelProps,
} from "recharts";
import { cn } from "@multica/ui/lib/utils";
import {
  ChartContainer,
  ChartLegend,
  ChartLegendContent,
  ChartTooltip,
  ChartTooltipContent,
  type ChartConfig,
} from "@multica/ui/components/ui/chart";
import { useT } from "../../i18n";

/** A titled chart card; the figure is named by its title. */
export function ChartCard({
  title,
  sub,
  wide,
  children,
}: {
  title: string;
  sub?: string;
  wide?: boolean;
  children: ReactNode;
}) {
  const id = useId();
  return (
    <figure
      aria-labelledby={id}
      className={cn("grid min-w-0 content-start gap-3 rounded-lg border bg-card p-4", wide && "@3xl:col-span-2")}
    >
      <div>
        <h3 id={id} className="text-body font-semibold">
          {title}
        </h3>
        {sub && <p className="mt-0.5 text-caption text-muted-foreground">{sub}</p>}
      </div>
      {children}
    </figure>
  );
}

/** A week on the x-axis: its label ("Oct 19") and each series' value. */
export interface WeekPoint {
  label: string;
  opened: number;
  merged: number;
  median: number | null;
}

/**
 * A series' name and last value, right of its last point. `dy` nudges two
 * labels apart when their lines end close together.
 */
function endLabel(text: (value: number) => string, last: number, dy = 0) {
  return function render({ x, y, index, value }: LabelProps) {
    if (index !== last || typeof x !== "number" || typeof y !== "number") return null;
    if (typeof value !== "number") return null;
    return (
      <text x={x + 8} y={y + dy} dominantBaseline="middle" className="fill-foreground text-caption">
        {text(value)}
      </text>
    );
  };
}

export const AXIS = { tickLine: false, axisLine: false, tickMargin: 8 } as const;

/** The merged series is dashed, so the two lines differ by more than lightness. */
const MERGED_DASH = "4 3";

/** Line-style swatches for the legend and tooltip: solid for opened, dashed for merged. */
function LineSwatch({ color, dash }: { color: string; dash?: string }) {
  return (
    <svg viewBox="0 0 12 12" aria-hidden="true">
      <line x1="0" y1="6" x2="12" y2="6" stroke={color} strokeWidth={2} strokeDasharray={dash} />
    </svg>
  );
}
const OpenedSwatch = () => <LineSwatch color="var(--color-opened)" />;
const MergedSwatch = () => <LineSwatch color="var(--color-merged)" dash="3 2" />;

/**
 * The tooltip both line charts share: "Week of Oct 19", then each series.
 * `format` renders a single series' value with its unit; without it the
 * default rows show plain numbers. The series swatches come from the chart
 * config's icons, so the indicator stays "dot": "line" would nest the week
 * label inside a single row, which a custom row drops.
 */
function weekTooltip(
  weekOf: (label: string) => string,
  format?: { label: string; value: (value: number) => string },
) {
  return (
    <ChartTooltip
      content={
        <ChartTooltipContent
          indicator="dot"
          labelFormatter={(label) => weekOf(String(label))}
          formatter={
            format
              ? (value, _name, item) => (
                  <>
                    <span
                      className="w-1 shrink-0 self-stretch rounded-sm"
                      style={{ backgroundColor: item.color }}
                    />
                    <span className="flex flex-1 items-center justify-between gap-2 leading-none">
                      <span className="text-muted-foreground">{format.label}</span>
                      <span className="font-mono font-medium text-foreground tabular-nums">
                        {format.value(Number(value))}
                      </span>
                    </span>
                  </>
                )
              : undefined
          }
        />
      }
    />
  );
}

function useWeekOf() {
  const { t } = useT("pulls");
  return (date: string) => t(($) => $.insights.week_of, { date });
}

/** Opened and merged PRs per week: two lines on one axis, a legend and end labels. */
export function FlowChart({ data }: { data: WeekPoint[] }) {
  const { t } = useT("pulls");
  const weekOf = useWeekOf();
  const config = {
    opened: { label: t(($) => $.insights.opened), color: "var(--chart-1)", icon: OpenedSwatch },
    merged: { label: t(($) => $.insights.merged), color: "var(--chart-2)", icon: MergedSwatch },
  } satisfies ChartConfig;
  const last = data.length - 1;
  const end = data[last];
  const openedAbove = !end || end.opened >= end.merged;
  const named = (name: string) => (value: number) =>
    t(($) => $.insights.end_label, { name, value: String(value) });
  return (
    <ChartContainer config={config} className="aspect-auto h-56 w-full">
      <LineChart data={data} margin={{ top: 8, right: 88, left: 0, bottom: 0 }}>
        <CartesianGrid vertical={false} />
        <XAxis dataKey="label" {...AXIS} interval="preserveStartEnd" />
        <YAxis {...AXIS} allowDecimals={false} width="auto" />
        {weekTooltip(weekOf)}
        <ChartLegend content={<ChartLegendContent />} />
        <Line
          dataKey="opened"
          type="linear"
          stroke="var(--color-opened)"
          strokeWidth={2}
          dot={false}
          activeDot={{ r: 4 }}
          isAnimationActive={false}
          label={endLabel(named(config.opened.label), last, openedAbove ? -7 : 7)}
        />
        <Line
          dataKey="merged"
          type="linear"
          stroke="var(--color-merged)"
          strokeWidth={2}
          strokeDasharray={MERGED_DASH}
          dot={false}
          activeDot={{ r: 4 }}
          isAnimationActive={false}
          label={endLabel(named(config.merged.label), last, openedAbove ? 7 : -7)}
        />
      </LineChart>
    </ChartContainer>
  );
}

/** Median hours to first review per week, as a single shaded line. Weeks without reviews are gaps. */
export function ReviewChart({ data, hours }: { data: WeekPoint[]; hours: (value: number) => string }) {
  const { t } = useT("pulls");
  const weekOf = useWeekOf();
  const config = {
    median: { label: t(($) => $.insights.median), color: "var(--chart-1)" },
  } satisfies ChartConfig;
  return (
    <ChartContainer config={config} className="aspect-auto h-56 w-full">
      <AreaChart data={data} margin={{ top: 8, right: 88, left: 0, bottom: 0 }}>
        <CartesianGrid vertical={false} />
        <XAxis dataKey="label" {...AXIS} interval="preserveStartEnd" />
        <YAxis {...AXIS} width="auto" />
        {weekTooltip(weekOf, { label: config.median.label, value: hours })}
        <Area
          dataKey="median"
          type="linear"
          stroke="var(--color-median)"
          strokeWidth={2}
          fill="var(--color-median)"
          fillOpacity={0.12}
          dot={false}
          activeDot={{ r: 4 }}
          isAnimationActive={false}
          label={endLabel(
            (value) =>
              t(($) => $.insights.end_label, { name: config.median.label, value: hours(value) }),
            data.length - 1,
          )}
        />
      </AreaChart>
    </ChartContainer>
  );
}
