package prhub

import (
	"math"
	"slices"
	"time"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// InsightWeeks is how many weekly buckets Insights covers, the current week
// included.
const InsightWeeks = 8

// Week is one Monday-to-Monday UTC bucket of pull request activity.
type Week struct {
	WeekStart              time.Time
	Opened, Merged         int
	MedianFirstReviewHours *float64
}

// Headline is the summary shown above the weekly chart.
type Headline struct {
	Open, Drafts, OpenOverWeek                         int
	MedianFirstReviewHours, PrevMedianFirstReviewHours *float64
	MergedThisWeek, MergedLastWeek                     int
}

// Insights is the weekly activity summary for a set of pull requests.
type Insights struct {
	Weeks    [InsightWeeks]Week
	Headline Headline
}

// weekStart returns the Monday 00:00 UTC on or before t.
func weekStart(t time.Time) time.Time {
	t = t.UTC()
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	return day.AddDate(0, 0, -((int(day.Weekday()) + 6) % 7))
}

// ComputeInsights buckets history into the eight weeks ending with the one
// containing now. The headline open, draft and open-over-a-week counts come
// from open, which must hold every currently open or draft pull request, not
// just those within the window.
func ComputeInsights(history, open []db.PrHubPullRequest, now time.Time) Insights {
	var out Insights
	current := weekStart(now)
	first := current.AddDate(0, 0, -7*(InsightWeeks-1))
	for i := range out.Weeks {
		out.Weeks[i].WeekStart = first.AddDate(0, 0, 7*i)
	}
	// bucket maps a timestamp to its week index, or -1 outside the window.
	bucket := func(t time.Time) int {
		if t.Before(first) || !t.Before(current.AddDate(0, 0, 7)) {
			return -1
		}
		return int(weekStart(t).Sub(first) / (7 * 24 * time.Hour))
	}

	var reviewHours [InsightWeeks][]float64
	for _, pr := range history {
		if pr.GhCreatedAt.Valid {
			if i := bucket(pr.GhCreatedAt.Time); i >= 0 {
				out.Weeks[i].Opened++
			}
		}
		if pr.MergedAt.Valid {
			if i := bucket(pr.MergedAt.Time); i >= 0 {
				out.Weeks[i].Merged++
			}
		}
		if pr.FirstReviewAt.Valid && pr.GhCreatedAt.Valid {
			// A review dated before the PR was opened is bad data; skip it.
			if d := pr.FirstReviewAt.Time.Sub(pr.GhCreatedAt.Time); d >= 0 {
				if i := bucket(pr.FirstReviewAt.Time); i >= 0 {
					reviewHours[i] = append(reviewHours[i], d.Hours())
				}
			}
		}
	}
	weekAgo := now.Add(-7 * 24 * time.Hour)
	for _, pr := range open {
		if pr.State != "open" && pr.State != "draft" {
			continue
		}
		out.Headline.Open++
		if pr.State == "draft" {
			out.Headline.Drafts++
		}
		if pr.GhCreatedAt.Valid && pr.GhCreatedAt.Time.Before(weekAgo) {
			out.Headline.OpenOverWeek++
		}
	}
	for i := range out.Weeks {
		out.Weeks[i].MedianFirstReviewHours = median(reviewHours[i])
	}
	last := InsightWeeks - 1
	out.Headline.MedianFirstReviewHours = out.Weeks[last].MedianFirstReviewHours
	out.Headline.PrevMedianFirstReviewHours = out.Weeks[last-1].MedianFirstReviewHours
	out.Headline.MergedThisWeek = out.Weeks[last].Merged
	out.Headline.MergedLastWeek = out.Weeks[last-1].Merged
	return out
}

// median returns the median rounded to one decimal, or nil for no values.
func median(values []float64) *float64 {
	if len(values) == 0 {
		return nil
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	mid := len(sorted) / 2
	m := sorted[mid]
	if len(sorted)%2 == 0 {
		m = (sorted[mid-1] + sorted[mid]) / 2
	}
	m = math.Round(m*10) / 10
	return &m
}
