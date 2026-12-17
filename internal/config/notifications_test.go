package config

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestNotificationsDefaultsAndExplicitValues(t *testing.T) {
	ws := t.TempDir()
	baseYAML := `version: "1"
preset: solo
roles:
  default: buddy
agents:
  buddy:
    description: Buddy
executor:
  type: echo
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(baseYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load default failed: %v", err)
	}
	if cfg.Notifications.QuietHours.Enabled {
		t.Fatal("expected quiet_hours.enabled=false by default")
	}
	if cfg.Notifications.QuietHours.EffectiveTimezone() != DefaultQuietHoursTimezone {
		t.Fatalf("expected default quiet_hours timezone %q, got %q", DefaultQuietHoursTimezone, cfg.Notifications.QuietHours.EffectiveTimezone())
	}
	if !cfg.Notifications.QuietHours.ShouldBypassHighRisk() {
		t.Fatal("expected quiet_hours.bypass_high_risk default true")
	}
	if cfg.Notifications.ValueDigest.Enabled {
		t.Fatal("expected value_digest.enabled=false by default")
	}
	if cfg.Notifications.ValueDigest.EffectiveSchedule() != ValueDigestScheduleWeekly {
		t.Fatalf("expected default schedule weekly, got %q", cfg.Notifications.ValueDigest.EffectiveSchedule())
	}
	if cfg.Notifications.ValueDigest.EffectiveHour() != DefaultValueDigestHour {
		t.Fatalf("expected default hour 9, got %d", cfg.Notifications.ValueDigest.EffectiveHour())
	}
	if cfg.Notifications.ValueDigest.EffectiveWeekday() != time.Monday {
		t.Fatalf("expected default weekday Monday, got %v", cfg.Notifications.ValueDigest.EffectiveWeekday())
	}

	explicitYAML := baseYAML + `
notifications:
  quiet_hours:
    enabled: true
    start: "23:00"
    end: "08:00"
    timezone: "Asia/Shanghai"
    bypass_high_risk: false
  value_digest:
    enabled: true
    schedule: daily
    hour: 0
    weekday: friday
    timezone: "UTC"
    channel: telegram
    target: "12345"
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(explicitYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg2, err := Load(ws, "")
	if err != nil {
		t.Fatalf("Load explicit notifications failed: %v", err)
	}
	if !cfg2.Notifications.QuietHours.Enabled || cfg2.Notifications.QuietHours.Start != "23:00" || cfg2.Notifications.QuietHours.End != "08:00" {
		t.Fatalf("unexpected quiet_hours: %+v", cfg2.Notifications.QuietHours)
	}
	if cfg2.Notifications.QuietHours.ShouldBypassHighRisk() {
		t.Fatal("expected explicit bypass_high_risk=false to be preserved")
	}
	if cfg2.Notifications.ValueDigest.EffectiveSchedule() != ValueDigestScheduleDaily {
		t.Fatalf("expected daily schedule, got %q", cfg2.Notifications.ValueDigest.EffectiveSchedule())
	}
	if cfg2.Notifications.ValueDigest.EffectiveHour() != 0 {
		t.Fatalf("expected explicit hour=0 to be preserved, got %d", cfg2.Notifications.ValueDigest.EffectiveHour())
	}
	if cfg2.Notifications.ValueDigest.EffectiveWeekday() != time.Friday {
		t.Fatalf("expected Friday, got %v", cfg2.Notifications.ValueDigest.EffectiveWeekday())
	}
	if cfg2.Notifications.ValueDigest.Channel != "telegram" || cfg2.Notifications.ValueDigest.Target != "12345" {
		t.Fatalf("unexpected value_digest routing: %+v", cfg2.Notifications.ValueDigest)
	}
}

func TestNotificationsValidation(t *testing.T) {
	baseCfg := func() *Config {
		return &Config{
			Gate:     GateConfig{Mode: GateAuto},
			Roles:    RolesConfig{Default: "assistant"},
			Agents:   map[string]AgentConfig{"assistant": {Description: "default"}},
			Executor: ExecutorConfig{Type: "echo"},
		}
	}

	cases := []struct {
		name      string
		mutate    func(*Config)
		wantErrIn string
	}{
		{
			name: "quiet_hours enabled without start",
			mutate: func(c *Config) {
				c.Notifications.QuietHours = QuietHoursConfig{Enabled: true, End: "08:00"}
			},
			wantErrIn: "quiet_hours.start is required",
		},
		{
			name: "quiet_hours enabled without end",
			mutate: func(c *Config) {
				c.Notifications.QuietHours = QuietHoursConfig{Enabled: true, Start: "23:00"}
			},
			wantErrIn: "quiet_hours.end is required",
		},
		{
			name: "quiet_hours bad start format",
			mutate: func(c *Config) {
				c.Notifications.QuietHours = QuietHoursConfig{Enabled: true, Start: "25:00", End: "08:00"}
			},
			wantErrIn: "HH:MM",
		},
		{
			name: "quiet_hours single digit hour rejected",
			mutate: func(c *Config) {
				c.Notifications.QuietHours = QuietHoursConfig{Enabled: true, Start: "8:00", End: "09:00"}
			},
			wantErrIn: "HH:MM",
		},
		{
			name: "quiet_hours bad end minutes",
			mutate: func(c *Config) {
				c.Notifications.QuietHours = QuietHoursConfig{Enabled: true, Start: "23:00", End: "08:60"}
			},
			wantErrIn: "HH:MM",
		},
		{
			name: "quiet_hours equal start and end",
			mutate: func(c *Config) {
				c.Notifications.QuietHours = QuietHoursConfig{Enabled: true, Start: "23:00", End: "23:00"}
			},
			wantErrIn: "must not be equal",
		},
		{
			name: "quiet_hours invalid timezone",
			mutate: func(c *Config) {
				c.Notifications.QuietHours = QuietHoursConfig{Enabled: true, Start: "23:00", End: "08:00", Timezone: "Mars/Olympus"}
			},
			wantErrIn: "quiet_hours.timezone",
		},
		{
			name: "value_digest invalid schedule",
			mutate: func(c *Config) {
				c.Notifications.ValueDigest = ValueDigestConfig{Enabled: true, Schedule: "monthly"}
			},
			wantErrIn: "value_digest.schedule",
		},
		{
			name: "value_digest hour negative",
			mutate: func(c *Config) {
				h := -1
				c.Notifications.ValueDigest = ValueDigestConfig{Enabled: true, Hour: &h}
			},
			wantErrIn: "value_digest.hour",
		},
		{
			name: "value_digest hour 24",
			mutate: func(c *Config) {
				h := 24
				c.Notifications.ValueDigest = ValueDigestConfig{Enabled: true, Hour: &h}
			},
			wantErrIn: "value_digest.hour",
		},
		{
			name: "value_digest invalid weekday",
			mutate: func(c *Config) {
				c.Notifications.ValueDigest = ValueDigestConfig{Enabled: true, Weekday: "funday"}
			},
			wantErrIn: "value_digest.weekday",
		},
		{
			name: "value_digest invalid timezone",
			mutate: func(c *Config) {
				c.Notifications.ValueDigest = ValueDigestConfig{Enabled: true, Timezone: "Invalid/Zone"}
			},
			wantErrIn: "value_digest.timezone",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseCfg()
			tc.mutate(cfg)
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("expected validation error containing %q, got nil", tc.wantErrIn)
			}
			if !errors.Is(err, errcode.ErrConfigInvalid) {
				t.Fatalf("expected ErrConfigInvalid, got %v", err)
			}
			if !strings.Contains(err.Error(), tc.wantErrIn) {
				t.Fatalf("expected error containing %q, got %q", tc.wantErrIn, err.Error())
			}
		})
	}
}

func TestBudgetCalculateCacheSavings(t *testing.T) {
	b := BudgetConfig{
		Pricing: map[string]ModelPricing{
			"model-a": {
				InputPer1M:     3.0,
				OutputPer1M:    15.0,
				CacheReadPer1M: 0.3,
			},
		},
	}
	// 100,000 cache read tokens save (3.0 - 0.3) * 0.1 = $0.27.
	got := b.CalculateCacheSavings("model-a", 100_000)
	if math.Abs(got-0.27) > 1e-9 {
		t.Fatalf("expected $0.27 cache savings, got %.9f", got)
	}
	if b.CalculateCacheSavings("unknown-model", 100_000) != 0 {
		t.Fatal("expected 0 savings for unknown model")
	}
	if b.CalculateCacheSavings("model-a", 0) != 0 {
		t.Fatal("expected 0 savings for 0 cache read tokens")
	}
}
