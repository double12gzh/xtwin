package store

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"
	"time"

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
	tx, err := s.db.BeginTx(ctx, nil)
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
	const ddl = `
CREATE TABLE IF NOT EXISTS usage_logs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	request_id TEXT NOT NULL DEFAULT '',
	actor TEXT NOT NULL DEFAULT '',
	agent_name TEXT NOT NULL DEFAULT '',
	executor TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	prompt_tokens INTEGER NOT NULL DEFAULT 0,
	completion_tokens INTEGER NOT NULL DEFAULT 0,
	cache_read_tokens INTEGER NOT NULL DEFAULT 0,
	cache_creation_tokens INTEGER NOT NULL DEFAULT 0,
	total_tokens INTEGER NOT NULL DEFAULT 0,
	cost_usd REAL NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_usage_logs_created ON usage_logs(created_at DESC);
`
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return errcode.ErrInternal.WithMsg(usageMigrationErrMsg).Wrap(err)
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
	_, err := s.db.ExecContext(
		ctx,
		`INSERT INTO usage_logs (
			request_id, actor, agent_name, executor, model,
			prompt_tokens, completion_tokens, cache_read_tokens, cache_creation_tokens, total_tokens,
			cost_usd, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		entry.RequestID, entry.Actor, entry.AgentName, entry.Executor, entry.Model,
		entry.PromptTokens, entry.CompletionTokens, entry.CacheReadTokens, entry.CacheCreationTokens, entry.TotalTokens,
		entry.CostUSD, entry.CreatedAt,
	)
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

	startStr := monthStart.Format(time.RFC3339)
	endStr := monthEnd.Format(time.RFC3339)

	rows, err := s.db.QueryContext(
		ctx,
		`SELECT agent_name, COUNT(*),
		        COALESCE(SUM(prompt_tokens), 0),
		        COALESCE(SUM(completion_tokens), 0),
		        COALESCE(SUM(cache_read_tokens), 0),
		        COALESCE(SUM(cache_creation_tokens), 0),
		        COALESCE(SUM(total_tokens), 0),
		        COALESCE(SUM(cost_usd), 0)
		 FROM usage_logs
		 WHERE created_at >= ? AND created_at < ?
		 GROUP BY agent_name
		 ORDER BY SUM(cost_usd) DESC, SUM(total_tokens) DESC, agent_name ASC`,
		startStr, endStr,
	)
	if err != nil {
		return UsageSummary{}, errcode.ErrInternal.Wrap(err)
	}
	defer rows.Close()

	summary := UsageSummary{
		Month:           ym,
		MonthlyLimitUSD: limitUSD,
		RiskLevel:       BudgetRiskSafe,
		ByAgent:         make([]AgentUsage, 0),
	}
	for rows.Next() {
		var a AgentUsage
		if scanErr := rows.Scan(
			&a.AgentName, &a.Calls,
			&a.PromptTokens, &a.CompletionTokens, &a.CacheReadTokens, &a.CacheCreationTokens, &a.TotalTokens,
			&a.CostUSD,
		); scanErr != nil {
			return UsageSummary{}, errcode.ErrInternal.Wrap(scanErr)
		}
		a.CostUSD = round6(a.CostUSD)
		summary.ByAgent = append(summary.ByAgent, a)
		summary.Calls += a.Calls
		summary.PromptTokens += a.PromptTokens
		summary.CompletionTokens += a.CompletionTokens
		summary.CacheReadTokens += a.CacheReadTokens
		summary.CacheCreationTokens += a.CacheCreationTokens
		summary.TotalTokens += a.TotalTokens
		summary.TotalCostUSD += a.CostUSD
	}
	if err := rows.Err(); err != nil {
		return UsageSummary{}, errcode.ErrInternal.Wrap(err)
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

func round6(v float64) float64 {
	return math.Round(v*1_000_000) / 1_000_000
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}
