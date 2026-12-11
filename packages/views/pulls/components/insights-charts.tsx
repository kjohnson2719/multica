"use client";

import { useId, type ReactNode } from "react";
import {
  Area,
  AreaChart,
  Bar,
  BarChart,
  CartesianGrid,
  Cell,
  LabelList,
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
function endLabel(name: string, last: number, format: (value: number) => string, dy = 0) {
  return function render({ x, y, index, value }: LabelProps) {
    if (index !== last || typeof x !== "number" || typeof y !== "number") return null;
    if (typeof value !== "number") return null;
    return (
      <text x={x + 8} y={y + dy} dominantBaseline="middle" className="fill-foreground text-caption">
        {name} {format(value)}
      </text>
    );
  };
}

const AXIS = { tickLine: false, axisLine: false, tickMargin: 8 } as const;

/** The tooltip both line charts share: "Week of Oct 19", then each series. */
function weekTooltip(weekOf: (label: string) => string) {
  return (
    <ChartTooltip
      content={
        <ChartTooltipContent indicator="line" labelFormatter={(label) => weekOf(String(label))} />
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
    opened: { label: t(($) => $.insights.opened), color: "var(--chart-1)" },
    merged: { label: t(($) => $.insights.merged), color: "var(--chart-2)" },
  } satisfies ChartConfig;
  const last = data.length - 1;
  const end = data[last];
  const openedAbove = !end || end.opened >= end.merged;
  const plain = (value: number) => String(value);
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
          label={endLabel(config.opened.label, last, plain, openedAbove ? -7 : 7)}
        />
        <Line
          dataKey="merged"
          type="linear"
          stroke="var(--color-merged)"
          strokeWidth={2}
          dot={false}
          activeDot={{ r: 4 }}
          isAnimationActive={false}
          label={endLabel(config.merged.label, last, plain, openedAbove ? 7 : -7)}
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
        {weekTooltip(weekOf)}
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
          label={endLabel(config.median.label, data.length - 1, hours)}
        />
      </AreaChart>
    </ChartContainer>
  );
}

const BUCKET_KEYS = [
  "under_day",
  "one_to_three_days",
  "three_to_seven_days",
  "one_to_four_weeks",
  "over_four_weeks",
] as const;
/** Buckets from this index on are older than a week. */
const FIRST_OLD_BUCKET = 3;

/** Open PRs by age; buckets past a week take the second colour. */
export function AgeChart({ counts }: { counts: number[] }) {
  const { t } = useT("pulls");
  const config = {
    count: { label: t(($) => $.insights.open), color: "var(--chart-1)" },
  } satisfies ChartConfig;
  const data = BUCKET_KEYS.map((key, i) => ({
    label: t(($) => $.insights.buckets[key]),
    count: counts[i] ?? 0,
    fill: i >= FIRST_OLD_BUCKET ? "var(--chart-2)" : "var(--chart-1)",
  }));
  return (
    <ChartContainer config={config} className="aspect-auto h-48 w-full">
      <BarChart data={data} margin={{ top: 16, right: 0, left: 0, bottom: 0 }}>
        <CartesianGrid vertical={false} />
        <XAxis dataKey="label" {...AXIS} />
        <YAxis {...AXIS} allowDecimals={false} width="auto" />
        <ChartTooltip
          content={
            <ChartTooltipContent
              labelFormatter={(label) => t(($) => $.insights.age_open, { age: String(label) })}
            />
          }
        />
        <Bar dataKey="count" radius={[3, 3, 0, 0]} isAnimationActive={false}>
          {data.map((entry) => (
            <Cell key={entry.label} fill={entry.fill} />
          ))}
        </Bar>
      </BarChart>
    </ChartContainer>
  );
}

export interface BarRow {
  /** What a click selects (an author login), or null when the row isn't clickable. */
  key: string | null;
  name: string;
  count: number;
}

const ROW_HEIGHT = 28;

/** Horizontal bars, most first, with the count at each bar's end. */
export function HBarChart({
  rows,
  seriesLabel,
  onSelect,
}: {
  rows: BarRow[];
  seriesLabel: string;
  onSelect?: (key: string) => void;
}) {
  const { t } = useT("pulls");
  if (rows.length === 0) {
    return <p className="text-caption text-muted-foreground">{t(($) => $.insights.nothing)}</p>;
  }
  const config = { count: { label: seriesLabel, color: "var(--chart-1)" } } satisfies ChartConfig;
  return (
    <ChartContainer
      config={config}
      className="aspect-auto w-full"
      style={{ height: rows.length * ROW_HEIGHT + 8 }}
      initialDimension={{ width: 320, height: rows.length * ROW_HEIGHT + 8 }}
    >
      <BarChart data={rows} layout="vertical" margin={{ top: 4, right: 32, left: 0, bottom: 4 }}>
        <XAxis type="number" dataKey="count" hide allowDecimals={false} />
        <YAxis type="category" dataKey="name" {...AXIS} width={120} />
        <ChartTooltip cursor={false} content={<ChartTooltipContent hideLabel nameKey="count" />} />
        <Bar
          dataKey="count"
          fill="var(--color-count)"
          radius={[0, 4, 4, 0]}
          barSize={12}
          isAnimationActive={false}
          className={onSelect ? "cursor-pointer" : undefined}
          onClick={(item) => {
            const key = (item.payload as BarRow | undefined)?.key;
            if (onSelect && key) onSelect(key);
          }}
        >
          <LabelList dataKey="count" position="right" className="fill-foreground tabular-nums" />
        </Bar>
      </BarChart>
    </ChartContainer>
  );
}
