"use client";

import type { KeyboardEvent } from "react";
import { Bar, BarChart, CartesianGrid, Cell, LabelList, XAxis, YAxis } from "recharts";
import { cn } from "@multica/ui/lib/utils";
import {
  ChartContainer,
  ChartTooltip,
  ChartTooltipContent,
  type ChartConfig,
} from "@multica/ui/components/ui/chart";
import { useT } from "../../i18n";
import { AXIS } from "./insights-charts";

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
const TICK_WIDTH = 120;

interface TickProps {
  x?: number | string;
  y?: number | string;
  index?: number;
}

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

  // With onSelect, each selectable row's name is a button, so the drill-down
  // works from the keyboard and reads to screen readers, not only on a bar click.
  const tick = ({ x, y, index }: TickProps) => {
    const row = index === undefined ? undefined : rows[index];
    if (!row || typeof x !== "number" || typeof y !== "number") return <g />;
    const key = onSelect ? row.key : null;
    const select = () => {
      if (key) onSelect?.(key);
    };
    const onKeyDown = (event: KeyboardEvent<SVGTextElement>) => {
      if (event.key !== "Enter" && event.key !== " ") return;
      event.preventDefault();
      select();
    };
    return (
      <text
        x={x - 8}
        y={y}
        textAnchor="end"
        dominantBaseline="middle"
        className={cn(
          "text-caption",
          key
            ? "cursor-pointer fill-foreground outline-none hover:underline focus-visible:underline focus-visible:outline-2 focus-visible:outline-ring"
            : "fill-muted-foreground",
        )}
        {...(key && {
          role: "button",
          tabIndex: 0,
          "aria-label": t(($) => $.insights.author_open, { name: row.name, count: row.count }),
          onClick: select,
          onKeyDown,
        })}
      >
        {row.name}
      </text>
    );
  };

  return (
    <ChartContainer
      config={config}
      className="aspect-auto w-full"
      style={{ height: rows.length * ROW_HEIGHT + 8 }}
      initialDimension={{ width: 320, height: rows.length * ROW_HEIGHT + 8 }}
    >
      <BarChart data={rows} layout="vertical" margin={{ top: 4, right: 32, left: 0, bottom: 4 }}>
        <XAxis type="number" dataKey="count" hide allowDecimals={false} />
        <YAxis
          type="category"
          dataKey="name"
          {...AXIS}
          width={TICK_WIDTH}
          interval={0}
          tick={tick}
        />
        <ChartTooltip cursor={false} content={<ChartTooltipContent nameKey="count" />} />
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
