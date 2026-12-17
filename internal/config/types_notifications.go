package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Notification schedule and default constants.
const (
	ValueDigestScheduleDaily  = "daily"
	ValueDigestScheduleWeekly = "weekly"

	DefaultQuietHoursTimezone = "Local"
	DefaultValueDigestHour    = 9
	DefaultValueDigestWeekday = "monday"
)

// NotificationsConfig configures quiet-hours notification batching and periodic 0-Token value digests.
type NotificationsConfig struct {
	QuietHours  QuietHoursConfig  `json:"quiet_hours,omitempty" yaml:"quiet_hours,omitempty"`
	ValueDigest ValueDigestConfig `json:"value_digest,omitempty" yaml:"value_digest,omitempty"`
}

// QuietHoursConfig configures do-not-disturb windows during which low/normal notifications
// are batched until the quiet window ends, while high-risk alerts can optionally bypass.
type QuietHoursConfig struct {
	Enabled        bool   `json:"enabled" yaml:"enabled"`
	Start          string `json:"start,omitempty" yaml:"start,omitempty"`                       // HH:MM (24h, e.g. "23:00")
	End            string `json:"end,omitempty" yaml:"end,omitempty"`                           // HH:MM (24h, e.g. "08:00")
	Timezone       string `json:"timezone,omitempty" yaml:"timezone,omitempty"`                 // IANA timezone (default "Local")
	BypassHighRisk *bool  `json:"bypass_high_risk,omitempty" yaml:"bypass_high_risk,omitempty"` // default true
}

// EffectiveTimezone returns the configured IANA timezone or "Local" when unset.
func (q QuietHoursConfig) EffectiveTimezone() string {
	if tz := strings.TrimSpace(q.Timezone); tz != "" {
		return tz
	}
	return DefaultQuietHoursTimezone
}

// ShouldBypassHighRisk reports whether high-risk and critical alerts bypass quiet hours (defaults to true).
func (q QuietHoursConfig) ShouldBypassHighRisk() bool {
	return q.BypassHighRisk == nil || *q.BypassHighRisk
}

// ResolveLocation loads the configured timezone location (defaulting to time.Local).
func (q QuietHoursConfig) ResolveLocation() (*time.Location, error) {
	return LoadNotificationLocation(q.Timezone)
}

// ValueDigestConfig configures the built-in 0-Token periodic value digest background job.
type ValueDigestConfig struct {
	Enabled  bool   `json:"enabled" yaml:"enabled"`
	Schedule string `json:"schedule,omitempty" yaml:"schedule,omitempty"` // daily | weekly (default weekly)
	Hour     *int   `json:"hour,omitempty" yaml:"hour,omitempty"`         // 0-23 (default 9)
	Weekday  string `json:"weekday,omitempty" yaml:"weekday,omitempty"`   // monday..sunday (default monday)
	Timezone string `json:"timezone,omitempty" yaml:"timezone,omitempty"` // optional IANA timezone (fallback quiet_hours.timezone or Local)
	Channel  string `json:"channel,omitempty" yaml:"channel,omitempty"`
	Target   string `json:"target,omitempty" yaml:"target,omitempty"`
}

// EffectiveSchedule returns the normalized digest schedule ("daily" or "weekly", defaulting to "weekly").
func (v ValueDigestConfig) EffectiveSchedule() string {
	switch strings.ToLower(strings.TrimSpace(v.Schedule)) {
	case ValueDigestScheduleDaily:
		return ValueDigestScheduleDaily
	default:
		return ValueDigestScheduleWeekly
	}
}

// EffectiveHour returns the configured digest hour (0-23), defaulting to 9 when unset.
func (v ValueDigestConfig) EffectiveHour() int {
	if v.Hour == nil {
		return DefaultValueDigestHour
	}
	return *v.Hour
}

// EffectiveWeekday returns the configured weekday for weekly digests, defaulting to Monday.
func (v ValueDigestConfig) EffectiveWeekday() time.Weekday {
	if wd, ok := ParseWeekday(v.Weekday); ok {
		return wd
	}
	return time.Monday
}

// EffectiveWeekdayName returns the canonical lowercase English weekday name for weekly digests.
func (v ValueDigestConfig) EffectiveWeekdayName() string {
	return strings.ToLower(v.EffectiveWeekday().String())
}

// ResolveLocation loads the digest timezone, falling back to fallbackTZ or time.Local.
func (v ValueDigestConfig) ResolveLocation(fallbackTZ string) (*time.Location, error) {
	tz := strings.TrimSpace(v.Timezone)
	if tz == "" {
		tz = strings.TrimSpace(fallbackTZ)
	}
	return LoadNotificationLocation(tz)
}

// LoadNotificationLocation resolves an IANA timezone name (or empty / "Local" -> time.Local).
func LoadNotificationLocation(raw string) (*time.Location, error) {
	tz := strings.TrimSpace(raw)
	if tz == "" || strings.EqualFold(tz, DefaultQuietHoursTimezone) {
		return time.Local, nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("invalid IANA timezone %q: %w", raw, err)
	}
	return loc, nil
}

// ParseClockHHMM parses a strict 24-hour HH:MM clock string (00:00..23:59).
func ParseClockHHMM(raw string) (hour, minute int, ok bool) {
	s := strings.TrimSpace(raw)
	if len(s) != 5 || s[2] != ':' {
		return 0, 0, false
	}
	if !isASCIIDigit(s[0]) || !isASCIIDigit(s[1]) || !isASCIIDigit(s[3]) || !isASCIIDigit(s[4]) {
		return 0, 0, false
	}
	h, errH := strconv.Atoi(s[:2])
	m, errM := strconv.Atoi(s[3:])
	if errH != nil || errM != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, false
	}
	return h, m, true
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

// ParseWeekday parses an English weekday name (full name or 3-letter abbreviation, case-insensitive).
func ParseWeekday(raw string) (time.Weekday, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "sunday", "sun":
		return time.Sunday, true
	case "monday", "mon":
		return time.Monday, true
	case "tuesday", "tue":
		return time.Tuesday, true
	case "wednesday", "wed":
		return time.Wednesday, true
	case "thursday", "thu":
		return time.Thursday, true
	case "friday", "fri":
		return time.Friday, true
	case "saturday", "sat":
		return time.Saturday, true
	default:
		return time.Sunday, false
	}
}
