package postgres

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/internal/store/postgres/sqlcgen"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

// RecordUsage persists a token consumption and USD cost record.
func (s *Store) RecordUsage(ctx context.Context, entry store.UsageEntry) error {
	if entry.RequestID == "" {
		entry.RequestID = logger.RequestIDFromContext(ctx)
	}
	if entry.Actor == "" {
		entry.Actor = "anonymous"
	}
	if entry.TotalTokens <= 0 {
		entry.TotalTokens = entry.PromptTokens + entry.CompletionTokens
	}
	if strings.TrimSpace(entry.CreatedAt) == "" {
		entry.CreatedAt = nowRFC3339()
	}
	if err := s.queries.InsertUsageLog(ctx, sqlcgen.InsertUsageLogParams{
		RequestID:           entry.RequestID,
		Actor:               entry.Actor,
		AgentName:           entry.AgentName,
		Executor:            entry.Executor,
		Model:               entry.Model,
		PromptTokens:        int32(entry.PromptTokens),
		CompletionTokens:    int32(entry.CompletionTokens),
		CacheReadTokens:     int32(entry.CacheReadTokens),
		CacheCreationTokens: int32(entry.CacheCreationTokens),
		TotalTokens:         int32(entry.TotalTokens),
		CostUsd:             entry.CostUSD,
		CreatedAt:           entry.CreatedAt,
	}); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// MonthlyUsageSummary aggregates token usage and spend for yearMonth ("YYYY-MM", defaults to current UTC month).
func (s *Store) MonthlyUsageSummary(ctx context.Context, yearMonth string, limitUSD, warnPct float64) (store.UsageSummary, error) {
	now := time.Now().UTC()
	ym := strings.TrimSpace(yearMonth)
	if ym == "" {
		ym = now.Format("2006-01")
	}
	monthStart, err := time.Parse("2006-01", ym)
	if err != nil {
		return store.UsageSummary{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid month %q (expected YYYY-MM)", ym)).Wrap(err)
	}
	monthStart = monthStart.UTC()
	monthEnd := monthStart.AddDate(0, 1, 0)

	rows, err := s.queries.AggregateMonthlyUsageByAgent(ctx, sqlcgen.AggregateMonthlyUsageByAgentParams{
		StartTime: monthStart.Format(time.RFC3339),
		EndTime:   monthEnd.Format(time.RFC3339),
	})
	if err != nil {
		return store.UsageSummary{}, errcode.ErrInternal.Wrap(err)
	}

	summary := store.UsageSummary{
		Month:           ym,
		MonthlyLimitUSD: limitUSD,
		RiskLevel:       store.BudgetRiskSafe,
		ByAgent:         make([]store.AgentUsage, 0, len(rows)),
	}
	for _, row := range rows {
		a := store.AgentUsage{
			AgentName:           row.AgentName,
			Calls:               int(row.Calls),
			PromptTokens:        int(row.PromptTokens),
			CompletionTokens:    int(row.CompletionTokens),
			CacheReadTokens:     int(row.CacheReadTokens),
			CacheCreationTokens: int(row.CacheCreationTokens),
			TotalTokens:         int(row.TotalTokens),
			CostUSD:             round6(row.CostUsd),
		}
		summary.ByAgent = append(summary.ByAgent, a)
		summary.Calls += a.Calls
		summary.PromptTokens += a.PromptTokens
		summary.CompletionTokens += a.CompletionTokens
		summary.CacheReadTokens += a.CacheReadTokens
		summary.CacheCreationTokens += a.CacheCreationTokens
		summary.TotalTokens += a.TotalTokens
		summary.TotalCostUSD += a.CostUSD
	}
	summary.TotalCostUSD = round6(summary.TotalCostUSD)

	daysInMonth := int(math.Round(monthEnd.Sub(monthStart).Hours() / 24.0))
	switch {
	case now.Year() == monthStart.Year() && now.Month() == monthStart.Month():
		daysPassed := now.Day()
		if daysPassed < 1 {
			daysPassed = 1
		}
		summary.ProjectedMonthUSD = round6(summary.TotalCostUSD / float64(daysPassed) * float64(daysInMonth))
	case now.After(monthEnd) || now.Equal(monthEnd):
		summary.ProjectedMonthUSD = summary.TotalCostUSD
	default:
		summary.ProjectedMonthUSD = 0
	}

	if limitUSD > 0 {
		if warnPct <= 0 {
			warnPct = 80
		}
		summary.WarnPercent = warnPct
		summary.UsedPercent = round2((summary.TotalCostUSD / limitUSD) * 100.0)
		switch {
		case summary.TotalCostUSD >= limitUSD:
			summary.RiskLevel = store.BudgetRiskDanger
		case summary.UsedPercent >= warnPct || summary.ProjectedMonthUSD >= limitUSD:
			summary.RiskLevel = store.BudgetRiskWarning
		default:
			summary.RiskLevel = store.BudgetRiskSafe
		}
	}
	return summary, nil
}

// AgentUsageProfiles returns per-agent token & cache profiles for yearMonth ("YYYY-MM", defaults to current UTC month).
func (s *Store) AgentUsageProfiles(ctx context.Context, yearMonth string) ([]store.AgentUsageProfile, error) {
	return store.QueryAgentUsageProfiles(ctx, s.db, true, yearMonth, time.Now().UTC())
}

// UsageSummaryWindow aggregates usage_logs records within [start, end] UTC, grouped by model.
func (s *Store) UsageSummaryWindow(ctx context.Context, start, end time.Time) (store.UsageWindowSummary, error) {
	return store.QueryUsageSummaryWindow(ctx, s.db, true, start, end)
}

func round6(v float64) float64 {
	return math.Round(v*1_000_000) / 1_000_000
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}
