package store

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/store/sqlcgen"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

// Budget risk level constants.
const (
	BudgetRiskSafe    = "safe"
	BudgetRiskWarning = "warning"
	BudgetRiskDanger  = "danger"
)

// UsageEntry represents one persisted LLM/executor token & cost record.
type UsageEntry struct {
	ID                  int64   `json:"id"`
	RequestID           string  `json:"request_id"`
	Actor               string  `json:"actor"`
	AgentName           string  `json:"agent_name"`
	Executor            string  `json:"executor"`
	Model               string  `json:"model"`
	PromptTokens        int     `json:"prompt_tokens"`
	CompletionTokens    int     `json:"completion_tokens"`
	CacheReadTokens     int     `json:"cache_read_tokens"`
	CacheCreationTokens int     `json:"cache_creation_tokens"`
	TotalTokens         int     `json:"total_tokens"`
	CostUSD             float64 `json:"cost_usd"`
	CreatedAt           string  `json:"created_at"`
}

// AgentUsage aggregates monthly token consumption and spend for one agent.
type AgentUsage struct {
	AgentName           string  `json:"agent_name"`
	Calls               int     `json:"calls"`
	PromptTokens        int     `json:"prompt_tokens"`
	CompletionTokens    int     `json:"completion_tokens"`
	CacheReadTokens     int     `json:"cache_read_tokens"`
	CacheCreationTokens int     `json:"cache_creation_tokens"`
	TotalTokens         int     `json:"total_tokens"`
	CostUSD             float64 `json:"cost_usd"`
}

// UsageSummary summarizes token usage, cost, linear month-end forecast, and risk level for a month.
type UsageSummary struct {
	Month               string       `json:"month"`
	Calls               int          `json:"calls"`
	PromptTokens        int          `json:"prompt_tokens"`
	CompletionTokens    int          `json:"completion_tokens"`
	CacheReadTokens     int          `json:"cache_read_tokens"`
	CacheCreationTokens int          `json:"cache_creation_tokens"`
	TotalTokens         int          `json:"total_tokens"`
	TotalCostUSD        float64      `json:"total_cost_usd"`
	MonthlyLimitUSD     float64      `json:"monthly_limit_usd,omitempty"`
	WarnPercent         float64      `json:"warn_percent,omitempty"`
	UsedPercent         float64      `json:"used_percent,omitempty"`
	ProjectedMonthUSD   float64      `json:"projected_month_usd,omitempty"`
	RiskLevel           string       `json:"risk_level"`
	ByAgent             []AgentUsage `json:"by_agent"`
}

const usageMigrationErrMsg = "usage migration failed"

func (s *Store) migrateUsage(ctx context.Context) error {
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return errcode.ErrInternal.WithMsg(usageMigrationErrMsg).Wrap(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := migrateUsageTx(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return errcode.ErrInternal.WithMsg(usageMigrationErrMsg).Wrap(err)
	}
	return nil
}

func migrateUsageTx(ctx context.Context, tx *sql.Tx) error {
	if err := execEmbeddedMigrationTx(ctx, tx, migrationUsage, usageMigrationErrMsg); err != nil {
		return err
	}
	return migrateSessionsTx(ctx, tx)
}

// RecordUsage persists a token consumption and USD cost record.
func (s *Store) RecordUsage(ctx context.Context, entry UsageEntry) error {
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
	err := s.q().InsertUsageLog(ctx, sqlcgen.InsertUsageLogParams{
		RequestID:           entry.RequestID,
		Actor:               entry.Actor,
		AgentName:           entry.AgentName,
		Executor:            entry.Executor,
		Model:               entry.Model,
		PromptTokens:        int64(entry.PromptTokens),
		CompletionTokens:    int64(entry.CompletionTokens),
		CacheReadTokens:     int64(entry.CacheReadTokens),
		CacheCreationTokens: int64(entry.CacheCreationTokens),
		TotalTokens:         int64(entry.TotalTokens),
		CostUsd:             entry.CostUSD,
		CreatedAt:           entry.CreatedAt,
	})
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

// MonthlyUsageSummary aggregates token usage and spend for yearMonth ("YYYY-MM", defaults to current UTC month).
func (s *Store) MonthlyUsageSummary(ctx context.Context, yearMonth string, limitUSD, warnPct float64) (UsageSummary, error) {
	return s.monthlyUsageSummaryAt(ctx, yearMonth, limitUSD, warnPct, time.Now().UTC())
}

func (s *Store) monthlyUsageSummaryAt(ctx context.Context, yearMonth string, limitUSD, warnPct float64, now time.Time) (UsageSummary, error) {
	ym := strings.TrimSpace(yearMonth)
	if ym == "" {
		ym = now.UTC().Format("2006-01")
	}
	monthStart, err := time.Parse("2006-01", ym)
	if err != nil {
		return UsageSummary{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid month %q (expected YYYY-MM)", ym)).Wrap(err)
	}
	monthStart = monthStart.UTC()
	monthEnd := monthStart.AddDate(0, 1, 0)

	rows, err := s.rq().AggregateMonthlyUsageByAgent(ctx, sqlcgen.AggregateMonthlyUsageByAgentParams{
		StartTime: monthStart.Format(time.RFC3339),
		EndTime:   monthEnd.Format(time.RFC3339),
	})
	if err != nil {
		return UsageSummary{}, errcode.ErrInternal.Wrap(err)
	}

	summary := UsageSummary{
		Month:           ym,
		MonthlyLimitUSD: limitUSD,
		RiskLevel:       BudgetRiskSafe,
		ByAgent:         make([]AgentUsage, 0, len(rows)),
	}
	for _, row := range rows {
		a := AgentUsage{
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

	// Linear month-end spend projection based on elapsed days in the requested month.
	daysInMonth := int(math.Round(monthEnd.Sub(monthStart).Hours() / 24.0))
	nowUTC := now.UTC()
	switch {
	case nowUTC.Year() == monthStart.Year() && nowUTC.Month() == monthStart.Month():
		daysPassed := nowUTC.Day()
		if daysPassed < 1 {
			daysPassed = 1
		}
		summary.ProjectedMonthUSD = round6(summary.TotalCostUSD / float64(daysPassed) * float64(daysInMonth))
	case nowUTC.After(monthEnd) || nowUTC.Equal(monthEnd):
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
			summary.RiskLevel = BudgetRiskDanger
		case summary.UsedPercent >= warnPct || summary.ProjectedMonthUSD >= limitUSD:
			summary.RiskLevel = BudgetRiskWarning
		default:
			summary.RiskLevel = BudgetRiskSafe
		}
	}

	return summary, nil
}

// AgentUsageProfile captures empirical monthly token, cache-read, and USD cost totals for one agent.
type AgentUsageProfile struct {
	AgentName                string  `json:"agent_name"`
	PrimaryModel             string  `json:"primary_model,omitempty"`
	Calls                    int     `json:"calls"`
	TotalPromptTokens        int     `json:"total_prompt_tokens"`
	TotalCompletionTokens    int     `json:"total_completion_tokens"`
	TotalCacheReadTokens     int     `json:"total_cache_read_tokens"`
	TotalCacheCreationTokens int     `json:"total_cache_creation_tokens"`
	ActualCostUSD            float64 `json:"actual_cost_usd"`
}

// AgentUsageProfiles returns per-agent token & cache profiles for yearMonth ("YYYY-MM", defaults to current UTC month).
func (s *Store) AgentUsageProfiles(ctx context.Context, yearMonth string) ([]AgentUsageProfile, error) {
	db, err := s.openReadDB()
	if err != nil {
		return nil, err
	}
	items, err := QueryAgentUsageProfiles(ctx, db, false, yearMonth, time.Now().UTC())
	return items, s.wrapSQLiteErr(err)
}

// QueryAgentUsageProfiles queries per-agent token, cache, and cost totals across SQLite or PostgreSQL,
// selecting each agent's dominant PrimaryModel by call count (tie-broken by spend, then model ASC).
func QueryAgentUsageProfiles(ctx context.Context, db *sql.DB, postgres bool, yearMonth string, now time.Time) ([]AgentUsageProfile, error) {
	ym := strings.TrimSpace(yearMonth)
	if ym == "" {
		ym = now.UTC().Format("2006-01")
	}
	monthStart, err := time.Parse("2006-01", ym)
	if err != nil {
		return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid month %q (expected YYYY-MM)", ym)).Wrap(err)
	}
	monthStart = monthStart.UTC()
	monthEnd := monthStart.AddDate(0, 1, 0)

	q := `
		SELECT agent_name,
		       COALESCE(model, '') AS model,
		       COUNT(*) AS calls,
		       COALESCE(SUM(prompt_tokens), 0),
		       COALESCE(SUM(completion_tokens), 0),
		       COALESCE(SUM(cache_read_tokens), 0),
		       COALESCE(SUM(cache_creation_tokens), 0),
		       COALESCE(SUM(cost_usd), 0)
		FROM usage_logs
		WHERE created_at >= ? AND created_at < ?
		GROUP BY agent_name, model`
	if postgres {
		q = `
		SELECT agent_name,
		       COALESCE(model, '') AS model,
		       COUNT(*) AS calls,
		       COALESCE(SUM(prompt_tokens), 0),
		       COALESCE(SUM(completion_tokens), 0),
		       COALESCE(SUM(cache_read_tokens), 0),
		       COALESCE(SUM(cache_creation_tokens), 0),
		       COALESCE(SUM(cost_usd), 0)
		FROM usage_logs
		WHERE created_at >= $1 AND created_at < $2
		GROUP BY agent_name, model`
	}

	rows, err := db.QueryContext(ctx, q, monthStart.Format(time.RFC3339), monthEnd.Format(time.RFC3339))
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	type agentAgg struct {
		profile   AgentUsageProfile
		rawCost   float64
		bestCalls int
		bestCost  float64
	}
	byAgent := make(map[string]*agentAgg, 8)
	for rows.Next() {
		var (
			agentName  string
			model      string
			calls      int
			promptTok  int
			compTok    int
			cacheRead  int
			cacheWrite int
			cost       float64
		)
		if scanErr := rows.Scan(
			&agentName,
			&model,
			&calls,
			&promptTok,
			&compTok,
			&cacheRead,
			&cacheWrite,
			&cost,
		); scanErr != nil {
			return nil, errcode.ErrInternal.Wrap(scanErr)
		}
		agg, exists := byAgent[agentName]
		if !exists {
			agg = &agentAgg{
				profile: AgentUsageProfile{AgentName: agentName},
			}
			byAgent[agentName] = agg
		}
		agg.profile.Calls += calls
		agg.profile.TotalPromptTokens += promptTok
		agg.profile.TotalCompletionTokens += compTok
		agg.profile.TotalCacheReadTokens += cacheRead
		agg.profile.TotalCacheCreationTokens += cacheWrite
		agg.rawCost += cost

		cleanModel := strings.TrimSpace(model)
		if cleanModel != "" {
			better := agg.profile.PrimaryModel == "" ||
				calls > agg.bestCalls ||
				(calls == agg.bestCalls && cost > agg.bestCost) ||
				(calls == agg.bestCalls && cost == agg.bestCost && cleanModel < agg.profile.PrimaryModel)
			if better {
				agg.profile.PrimaryModel = cleanModel
				agg.bestCalls = calls
				agg.bestCost = cost
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}

	list := make([]*agentAgg, 0, len(byAgent))
	for _, agg := range byAgent {
		agg.profile.ActualCostUSD = round6(agg.rawCost)
		list = append(list, agg)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].rawCost != list[j].rawCost {
			return list[i].rawCost > list[j].rawCost
		}
		if list[i].profile.TotalPromptTokens != list[j].profile.TotalPromptTokens {
			return list[i].profile.TotalPromptTokens > list[j].profile.TotalPromptTokens
		}
		return list[i].profile.AgentName < list[j].profile.AgentName
	})

	out := make([]AgentUsageProfile, len(list))
	for i, agg := range list {
		out[i] = agg.profile
	}
	return out, nil
}

// ModelUsageWindow captures aggregated token and USD spend metrics for one model within a time window.
type ModelUsageWindow struct {
	Model               string  `json:"model"`
	Calls               int     `json:"calls"`
	PromptTokens        int     `json:"prompt_tokens"`
	CompletionTokens    int     `json:"completion_tokens"`
	CacheReadTokens     int     `json:"cache_read_tokens"`
	CacheCreationTokens int     `json:"cache_creation_tokens"`
	TotalTokens         int     `json:"total_tokens"`
	CostUSD             float64 `json:"cost_usd"`
}

// UsageWindowSummary summarizes token consumption and spend over an arbitrary [start, end] UTC window.
type UsageWindowSummary struct {
	StartTime           string             `json:"start_time"`
	EndTime             string             `json:"end_time"`
	Calls               int                `json:"calls"`
	PromptTokens        int                `json:"prompt_tokens"`
	CompletionTokens    int                `json:"completion_tokens"`
	CacheReadTokens     int                `json:"cache_read_tokens"`
	CacheCreationTokens int                `json:"cache_creation_tokens"`
	TotalTokens         int                `json:"total_tokens"`
	TotalCostUSD        float64            `json:"total_cost_usd"`
	ByModel             []ModelUsageWindow `json:"by_model,omitempty"`
}

// UsageSummaryWindow aggregates usage_logs records within [start, end] UTC, grouped by model.
func (s *Store) UsageSummaryWindow(ctx context.Context, start, end time.Time) (UsageWindowSummary, error) {
	db, err := s.openReadDB()
	if err != nil {
		return UsageWindowSummary{}, err
	}
	res, err := QueryUsageSummaryWindow(ctx, db, false, start, end)
	return res, s.wrapSQLiteErr(err)
}

// QueryUsageSummaryWindow aggregates usage_logs rows within [start, end] UTC across SQLite or PostgreSQL.
func QueryUsageSummaryWindow(ctx context.Context, db *sql.DB, postgres bool, start, end time.Time) (UsageWindowSummary, error) {
	startUTC := start.UTC()
	endUTC := end.UTC()
	if endUTC.Before(startUTC) {
		return UsageWindowSummary{}, errcode.ErrParamInvalid.WithMsg("usage window end must not be before start")
	}
	startStr := startUTC.Format(time.RFC3339)
	endStr := endUTC.Format(time.RFC3339)

	q := `
		SELECT COALESCE(model, '') AS model,
		       COUNT(*) AS calls,
		       COALESCE(SUM(prompt_tokens), 0),
		       COALESCE(SUM(completion_tokens), 0),
		       COALESCE(SUM(cache_read_tokens), 0),
		       COALESCE(SUM(cache_creation_tokens), 0),
		       COALESCE(SUM(total_tokens), 0),
		       COALESCE(SUM(cost_usd), 0)
		FROM usage_logs
		WHERE created_at >= ? AND created_at <= ?
		GROUP BY COALESCE(model, '')
		ORDER BY SUM(cost_usd) DESC, model ASC`
	if postgres {
		q = `
		SELECT COALESCE(model, '') AS model,
		       COUNT(*) AS calls,
		       COALESCE(SUM(prompt_tokens), 0),
		       COALESCE(SUM(completion_tokens), 0),
		       COALESCE(SUM(cache_read_tokens), 0),
		       COALESCE(SUM(cache_creation_tokens), 0),
		       COALESCE(SUM(total_tokens), 0),
		       COALESCE(SUM(cost_usd), 0)
		FROM usage_logs
		WHERE created_at >= $1 AND created_at <= $2
		GROUP BY COALESCE(model, '')
		ORDER BY SUM(cost_usd) DESC, model ASC`
	}

	rows, err := db.QueryContext(ctx, q, startStr, endStr)
	if err != nil {
		return UsageWindowSummary{}, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	summary := UsageWindowSummary{
		StartTime: startStr,
		EndTime:   endStr,
	}
	for rows.Next() {
		var m ModelUsageWindow
		if scanErr := rows.Scan(
			&m.Model,
			&m.Calls,
			&m.PromptTokens,
			&m.CompletionTokens,
			&m.CacheReadTokens,
			&m.CacheCreationTokens,
			&m.TotalTokens,
			&m.CostUSD,
		); scanErr != nil {
			return UsageWindowSummary{}, errcode.ErrInternal.Wrap(scanErr)
		}
		m.CostUSD = round6(m.CostUSD)
		summary.ByModel = append(summary.ByModel, m)
		summary.Calls += m.Calls
		summary.PromptTokens += m.PromptTokens
		summary.CompletionTokens += m.CompletionTokens
		summary.CacheReadTokens += m.CacheReadTokens
		summary.CacheCreationTokens += m.CacheCreationTokens
		summary.TotalTokens += m.TotalTokens
		summary.TotalCostUSD += m.CostUSD
	}
	if err := rows.Err(); err != nil {
		return UsageWindowSummary{}, errcode.ErrInternal.Wrap(err)
	}
	summary.TotalCostUSD = round6(summary.TotalCostUSD)
	return summary, nil
}

func round6(v float64) float64 {
	return math.Round(v*1_000_000) / 1_000_000
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}
