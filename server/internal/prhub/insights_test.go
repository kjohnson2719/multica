package prhub

import (
	"testing"
	"time"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestComputeInsightsBuckets(t *testing.T) {
	now := at("2026-12-09T12:00:00Z") // a Wednesday
	review := func(created, reviewed string) db.PrHubPullRequest {
		return db.PrHubPullRequest{State: "merged", GhCreatedAt: ts(at(created)), FirstReviewAt: ts(at(reviewed))}
	}
	rows := []db.PrHubPullRequest{
		{State: "merged", GhCreatedAt: ts(at("2026-12-08T09:00:00Z")), MergedAt: ts(at("2026-12-09T09:00:00Z"))},
		// First-review turnarounds of 2h, 4h and 9h land in the current week.
		review("2026-12-07T01:00:00Z", "2026-12-07T03:00:00Z"),
		review("2026-12-07T01:00:00Z", "2026-12-07T05:00:00Z"),
		review("2026-12-07T01:00:00Z", "2026-12-07T10:00:00Z"),
		// Reviewed last week, merged the week before.
		{State: "merged", GhCreatedAt: ts(at("2026-11-25T00:00:00Z")), FirstReviewAt: ts(at("2026-12-02T00:00:00Z")), MergedAt: ts(at("2026-11-26T00:00:00Z"))},
		{State: "open", GhCreatedAt: ts(at("2026-12-01T00:00:00Z"))},
		{State: "draft", GhCreatedAt: ts(at("2026-12-08T00:00:00Z"))},
		// Outside the eight-week window: not bucketed.
		{State: "merged", GhCreatedAt: ts(at("2026-01-01T00:00:00Z")), MergedAt: ts(at("2026-01-02T00:00:00Z"))},
	}
	var open []db.PrHubPullRequest
	for _, pr := range rows {
		if pr.State == "open" || pr.State == "draft" {
			open = append(open, pr)
		}
	}
	got := ComputeInsights(rows, open, now)

	if len(got.Weeks) != 8 {
		t.Fatalf("weeks = %d, want 8", len(got.Weeks))
	}
	if want := at("2026-12-07T00:00:00Z"); !got.Weeks[7].WeekStart.Equal(want) {
		t.Fatalf("last week starts %v, want %v", got.Weeks[7].WeekStart, want)
	}
	if want := at("2026-10-19T00:00:00Z"); !got.Weeks[0].WeekStart.Equal(want) {
		t.Fatalf("first week starts %v, want %v", got.Weeks[0].WeekStart, want)
	}
	last := got.Weeks[7]
	if last.Opened != 5 || last.Merged != 1 {
		t.Fatalf("current week opened=%d merged=%d, want 5 and 1", last.Opened, last.Merged)
	}
	if last.MedianFirstReviewHours == nil || *last.MedianFirstReviewHours != 4 {
		t.Fatalf("current week median = %v, want 4", last.MedianFirstReviewHours)
	}
	prev := got.Weeks[6] // 2026-11-30
	if prev.Opened != 1 || prev.Merged != 0 {
		t.Fatalf("previous week opened=%d merged=%d, want 1 and 0", prev.Opened, prev.Merged)
	}
	if prev.MedianFirstReviewHours == nil || *prev.MedianFirstReviewHours != 168 {
		t.Fatalf("previous week median = %v, want 168", prev.MedianFirstReviewHours)
	}
	if got.Weeks[5].Merged != 1 { // week of 2026-11-23
		t.Fatalf("week of 11-23 merged = %d, want 1", got.Weeks[5].Merged)
	}

	h := got.Headline
	if h.Open != 2 || h.Drafts != 1 || h.OpenOverWeek != 1 {
		t.Fatalf("headline open=%d drafts=%d over=%d, want 2, 1, 1", h.Open, h.Drafts, h.OpenOverWeek)
	}
	if h.MergedThisWeek != 1 || h.MergedLastWeek != 0 {
		t.Fatalf("merged this=%d last=%d, want 1 and 0", h.MergedThisWeek, h.MergedLastWeek)
	}
	if h.MedianFirstReviewHours == nil || *h.MedianFirstReviewHours != 4 ||
		h.PrevMedianFirstReviewHours == nil || *h.PrevMedianFirstReviewHours != 168 {
		t.Fatalf("headline medians = %v / %v, want 4 / 168", h.MedianFirstReviewHours, h.PrevMedianFirstReviewHours)
	}
}

func TestComputeInsightsMondayBoundaryAndRounding(t *testing.T) {
	now := at("2026-12-13T23:59:00Z") // Sunday: still the week of 12-07
	rows := []db.PrHubPullRequest{
		{GhCreatedAt: ts(at("2026-12-07T00:00:00Z"))},
		{GhCreatedAt: ts(at("2026-12-06T23:59:59Z"))},
		{GhCreatedAt: ts(at("2026-12-01T00:00:00Z")), FirstReviewAt: ts(at("2026-12-08T01:00:00Z"))},
		{GhCreatedAt: ts(at("2026-12-01T00:00:00Z")), FirstReviewAt: ts(at("2026-12-08T01:10:00Z"))},
	}
	got := ComputeInsights(rows, nil, now)
	if !got.Weeks[7].WeekStart.Equal(at("2026-12-07T00:00:00Z")) {
		t.Fatalf("Sunday maps to week %v", got.Weeks[7].WeekStart)
	}
	if got.Weeks[7].Opened != 1 || got.Weeks[6].Opened != 3 {
		t.Fatalf("opened current=%d previous=%d, want 1 and 3", got.Weeks[7].Opened, got.Weeks[6].Opened)
	}
	// 169h and 169.1666h average to 169.0833h, rounded to one decimal.
	if m := got.Weeks[7].MedianFirstReviewHours; m == nil || *m != 169.1 {
		t.Fatalf("median = %v, want 169.1", m)
	}
}

func TestComputeInsightsEmptyMedianIsNil(t *testing.T) {
	got := ComputeInsights(nil, nil, at("2026-12-09T12:00:00Z"))
	for i, w := range got.Weeks {
		if w.MedianFirstReviewHours != nil || w.Opened != 0 || w.Merged != 0 {
			t.Fatalf("week %d not empty: %+v", i, w)
		}
	}
	if got.Headline.MedianFirstReviewHours != nil || got.Headline.PrevMedianFirstReviewHours != nil {
		t.Fatalf("headline medians not nil: %+v", got.Headline)
	}
}

func TestComputeInsightsOpenSetIncludesOldPRs(t *testing.T) {
	now := at("2026-12-09T12:00:00Z")
	old := db.PrHubPullRequest{State: "open", GhCreatedAt: ts(at("2026-09-10T00:00:00Z"))}
	got := ComputeInsights(nil, []db.PrHubPullRequest{old}, now)
	if got.Headline.Open != 1 || got.Headline.OpenOverWeek != 1 {
		t.Fatalf("headline open=%d over=%d, want 1 and 1", got.Headline.Open, got.Headline.OpenOverWeek)
	}
	for i, w := range got.Weeks {
		if w.Opened != 0 {
			t.Fatalf("week %d opened = %d, want 0", i, w.Opened)
		}
	}
}

func TestComputeInsightsReviewMedianEdgeCases(t *testing.T) {
	now := at("2026-12-09T12:00:00Z")
	rows := []db.PrHubPullRequest{
		// Created long before the window, first reviewed this week.
		{State: "merged", GhCreatedAt: ts(at("2026-09-20T00:00:00Z")), FirstReviewAt: ts(at("2026-12-07T01:00:00Z"))},
		// A review dated before creation is ignored.
		{State: "open", GhCreatedAt: ts(at("2026-12-08T10:00:00Z")), FirstReviewAt: ts(at("2026-12-08T09:00:00Z"))},
	}
	got := ComputeInsights(rows, nil, now)
	m := got.Weeks[7].MedianFirstReviewHours
	if want := at("2026-12-07T01:00:00Z").Sub(at("2026-09-20T00:00:00Z")).Hours(); m == nil || *m != want {
		t.Fatalf("median = %v, want %v from the old PR alone", m, want)
	}
}
