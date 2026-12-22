package main

import (
	"testing"
	"time"

	"github.com/naiba/proxyinabox/crawler"
	"github.com/naiba/proxyinabox/service"
)

func TestBacklogTrendRequiresTenMinutesAndThreeSamples(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	history := &backlogHistory{}
	old := service.MaintenanceStats{HealthyDue: 10, QuarantinedWaiting: 2}
	mid := service.MaintenanceStats{HealthyDue: 12, QuarantinedWaiting: 4}
	current := service.MaintenanceStats{HealthyDue: 15, Overdue: 2, QuarantinedWaiting: 6}
	history.record(now.Add(-10*time.Minute), old)
	if history.trend(now, current).Ready {
		t.Fatal("one sample cannot establish a trend")
	}
	history.record(now.Add(-5*time.Minute), mid)
	trend := history.trend(now, current)
	if !trend.Ready || !trend.DueStalled || !trend.DueGrowing || !trend.WaitingGrowing ||
		trend.DueDelta != 5 || trend.WaitingDelta != 4 || trend.WaitingBaseline != 2 {
		t.Fatalf("trend = %+v", trend)
	}
	if history.trend(now.Add(6*time.Minute), current).Ready {
		t.Fatal("old samples should not masquerade as a current trend")
	}
	shrinking := history.trend(now, service.MaintenanceStats{HealthyDue: 5, QuarantinedWaiting: 1})
	if !shrinking.Ready || shrinking.DueStalled || shrinking.WaitingGrowing || shrinking.DueDelta != -5 {
		t.Fatalf("shrinking backlog = %+v", shrinking)
	}
}

func TestGrowingBatchesWithinPollWindowAreNotStalled(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h := &backlogHistory{}
	h.record(now.Add(-10*time.Minute), service.MaintenanceStats{HealthyDue: 56})
	h.record(now.Add(-5*time.Minute), service.MaintenanceStats{QuarantinedReady: 73})
	m := maintenanceSnapshot{
		MaintenanceStats: service.MaintenanceStats{HealthyDue: 16, QuarantinedReady: 92, OldestDueSeconds: 182},
		RecentChecks:     crawler.VerificationStats{RoutineSuccess: 127, RoutineFailure: 954},
	}
	m.Trend = h.trend(now, m.MaintenanceStats)
	if !m.Trend.Ready || m.Trend.DueDelta != 52 || !m.Trend.DueGrowing || m.Trend.DueStalled {
		t.Fatalf("growth is informational when prior batches drained: %+v", m.Trend)
	}
	if got := classifyMaintenance(m, 303); got.Due != "green" || got.Checks != "neutral" {
		t.Fatalf("normal batches misclassified: %+v", got)
	}
	m.RecentChecks.RoutineSuccess = 0
	if got := classifyMaintenance(m, 303); got.Checks != "red" || got.Due != "green" {
		t.Fatalf("an actual verification outage must remain visible: %+v", got)
	}
}

func TestOverdueSeverityCountsOnlyMissedChecks(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h := &backlogHistory{}
	for _, age := range []time.Duration{10 * time.Minute, 5 * time.Minute} {
		h.record(now.Add(-age), service.MaintenanceStats{HealthyDue: 200})
	}
	for _, tc := range []struct {
		available, overdue int64
		want               string
	}{
		{0, 0, "green"}, {0, 1, "yellow"}, {50, 19, "yellow"}, {50, 20, "red"},
		{303, 60, "yellow"}, {303, 61, "red"}, {303, 0, "green"},
	} {
		m := maintenanceSnapshot{MaintenanceStats: service.MaintenanceStats{HealthyDue: 100, QuarantinedReady: 100, Overdue: tc.overdue}}
		m.Trend = h.trend(now, m.MaintenanceStats)
		if got := classifyMaintenance(m, tc.available); got.Due != tc.want || m.Trend.DueGrowing || m.Trend.DueStalled != (tc.overdue > 0) {
			t.Errorf("%+v: levels %+v, trend %+v", tc, got, m.Trend)
		}
	}
}

func TestClassifyMaintenanceSeparatesNormalAndAbnormalStates(t *testing.T) {
	m := maintenanceSnapshot{MaintenanceStats: service.MaintenanceStats{HealthyDue: 15, Overdue: 1, QuarantinedWaiting: 6},
		Trend:       backlogTrend{Ready: true, DueStalled: true, DueGrowing: true, WaitingGrowing: true, WaitingBaseline: 2},
		SourceTotal: 3, SourceErrors: 1, SourcePending: 1,
		RecentChecks: crawler.VerificationStats{RoutineSuccess: 8, RoutineFailure: 2, CandidateFailure: 100},
	}
	got := classifyMaintenance(m, 100)
	if got.Due != "yellow" || got.Waiting != "neutral" || got.Sources != "yellow" || got.Checks != "green" {
		t.Fatalf("moderate maintenance state = %+v", got)
	}
	m.QuarantinedWaiting = 12
	m.RecentChecks.RoutineSuccess = 7
	m.RecentChecks.RoutineFailure = 3
	got = classifyMaintenance(m, 100)
	if got.Waiting != "yellow" || got.Checks != "green" {
		t.Fatalf("rising retry queue and moderate routine failures = %+v", got)
	}

	m.HealthyDue = 25
	m.Overdue = 20
	m.QuarantinedWaiting = 30
	m.SourceErrors = 2
	m.SourcePending = 0
	m.RecentChecks.RoutineFailure = 11
	got = classifyMaintenance(m, 40)
	if got.Due != "red" || got.Waiting != "red" || got.Sources != "red" || got.Checks != "red" {
		t.Fatalf("critical maintenance state = %+v", got)
	}

	m = maintenanceSnapshot{MaintenanceStats: service.MaintenanceStats{HealthyDue: 1, QuarantinedWaiting: 20},
		SourceTotal: 3, SourcePending: 3,
	}
	got = classifyMaintenance(m, 100)
	if got.Due != "gray" || got.Waiting != "neutral" || got.Sources != "gray" || got.Checks != "gray" {
		t.Fatalf("startup state = %+v", got)
	}
	m.HealthyDue = 0
	if got := classifyMaintenance(m, 100); got.Due != "green" {
		t.Fatalf("empty backlog should be green even without history: %+v", got)
	}
	m.Trend = backlogTrend{Ready: true, DueStalled: false}
	m.HealthyDue = 15
	if got := classifyMaintenance(m, 100); got.Due != "green" {
		t.Fatalf("shrinking backlog should remain green: %+v", got)
	}
	m.HealthyDue = 25
	m.Trend.DueGrowing = true
	if got := classifyMaintenance(m, 100); got.Due != "green" {
		t.Fatalf("new backlog without sustained prior backlog should not be red: %+v", got)
	}
}

func TestClassifyMaintenanceTreatsPublicProxyChurnAsInformational(t *testing.T) {
	m := maintenanceSnapshot{
		MaintenanceStats: service.MaintenanceStats{HealthyDue: 2},
		Trend:            backlogTrend{Ready: true},
		SourceTotal:      16,
		RecentChecks:     crawler.VerificationStats{RoutineSuccess: 239, RoutineFailure: 2559},
	}
	if got := classifyMaintenance(m, 565); got.Checks != "neutral" {
		t.Fatalf("high churn without backlog = %q, want neutral", got.Checks)
	}
}
