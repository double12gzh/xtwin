package feishu

import (
	"context"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	defaultStreamIdleTimeout = 30 * time.Minute
	defaultStreamMaxAge      = 2 * time.Hour
	defaultLeaseCheckTick    = 15 * time.Second
	defaultLeaseTermGrace    = 3 * time.Second
	feishuAuthRefreshHint    = "run 'lark-cli auth login --recommend' to refresh Feishu authorization"
	feishuStreamRecoverHint  = "inspect lark-cli stream logs and verify network or 'lark-cli auth status --json'"
	maxSanitizedErrorLen     = 320
)

// StreamHealthSnapshot exposes sanitized in-memory health diagnostics for the Feishu lark-cli stream
// so runtime, scheduler, and Web Console incident detectors can inspect status without spawning subprocesses.
type StreamHealthSnapshot struct {
	Channel        string          `json:"channel"`
	Connected      bool            `json:"connected"`
	AuthExpired    bool            `json:"auth_expired"`
	State          sdk.HealthState `json:"state"`
	LastError      string          `json:"last_error,omitempty"`
	ActionHint     string          `json:"action_hint,omitempty"`
	ActiveStreams  int             `json:"active_streams"`
	LastActivityAt string          `json:"last_activity_at,omitempty"`
	LastErrorAt    string          `json:"last_error_at,omitempty"`
	LastRotatedAt  string          `json:"last_rotated_at,omitempty"`
	RotationCount  int64           `json:"rotation_count,omitempty"`
	UpdatedAt      string          `json:"updated_at,omitempty"`
}

type channelStreamState struct {
	mu              sync.Mutex
	activeChildPIDs map[string]int
	readyStreams    map[string]bool
	idleOverride    time.Duration
	maxAgeOverride  time.Duration
	tickOverride    time.Duration
	graceOverride   time.Duration
	authExpired     bool
	unhealthy       bool
	lastError       string
	lastErrorAt     time.Time
	lastActivityAt  time.Time
	lastRotatedAt   time.Time
	rotationCount   int64
	updatedAt       time.Time
}

var feishuAuthExpiredMarkers = []string{
	"99991663",
	"99991664",
	"99991668",
	"99991669",
	"99991671",
	"99991672",
	"99991677",
	"token expired",
	"token_expired",
	"expired_token",
	"invalid_token",
	"invalid_grant",
	"token invalid",
	"token revoked",
	"oauth revoked",
	"oauth expired",
	"refresh_token expired",
	"refresh token expired",
	"refresh_token invalid",
	"refresh token invalid",
	"invalid access token",
	"invalid_access_token",
	"access_token expired",
	"access token expired",
	"tenant_access_token invalid",
	"user_access_token expired",
	"user_access_token invalid",
	"auth expired",
	"authentication expired",
	"not authenticated",
	"not logged in",
	"please login",
	"re-login",
	"re-authorize",
	"lark-cli auth login",
	"401 unauthorized",
	"http 401",
	"status 401",
	"\"code\":401",
	"code=401",
}

// IsAuthExpiredError reports whether a raw Feishu/lark-cli error or stderr status line indicates
// expired, revoked, or invalid authentication credentials requiring operator re-authorization.
func IsAuthExpiredError(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" {
		return false
	}
	for _, marker := range feishuAuthExpiredMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func sanitizeStreamError(raw string) string {
	redacted := strings.TrimSpace(logger.RedactSecrets(raw))
	if len(redacted) > maxSanitizedErrorLen {
		return redacted[:maxSanitizedErrorLen] + "..."
	}
	return redacted
}

func (c *Channel) setLeaseTimingForTest(idle, maxAge, tick time.Duration) {
	c.stream.mu.Lock()
	defer c.stream.mu.Unlock()
	c.stream.idleOverride = idle
	c.stream.maxAgeOverride = maxAge
	c.stream.tickOverride = tick
}

func (c *Channel) setLeaseGraceForTest(grace time.Duration) {
	c.stream.mu.Lock()
	defer c.stream.mu.Unlock()
	c.stream.graceOverride = grace
}

func (c *Channel) effectiveLeaseTiming() (idle, maxAge, tick, grace time.Duration) {
	c.stream.mu.Lock()
	idle = c.stream.idleOverride
	maxAge = c.stream.maxAgeOverride
	tick = c.stream.tickOverride
	grace = c.stream.graceOverride
	c.stream.mu.Unlock()

	if idle == 0 {
		idle = defaultStreamIdleTimeout
	}
	if maxAge == 0 {
		maxAge = defaultStreamMaxAge
	}
	if tick <= 0 {
		tick = defaultLeaseCheckTick
	}
	if grace <= 0 {
		grace = defaultLeaseTermGrace
	}
	return idle, maxAge, tick, grace
}

func (c *Channel) registerActiveChild(eventKey string, pid int) {
	if c == nil || pid <= 0 {
		return
	}
	c.stream.mu.Lock()
	defer c.stream.mu.Unlock()
	if c.stream.activeChildPIDs == nil {
		c.stream.activeChildPIDs = make(map[string]int)
	}
	c.stream.activeChildPIDs[eventKey] = pid
}

func (c *Channel) unregisterActiveChild(eventKey string, pid int) {
	if c == nil {
		return
	}
	c.stream.mu.Lock()
	defer c.stream.mu.Unlock()
	if cur, ok := c.stream.activeChildPIDs[eventKey]; ok && cur == pid {
		delete(c.stream.activeChildPIDs, eventKey)
	}
	delete(c.stream.readyStreams, eventKey)
}

func (c *Channel) isOwnedActiveChild(eventKey string, cmd *exec.Cmd, childPID int) bool {
	if c == nil || cmd == nil || cmd.Process == nil || childPID <= 0 || cmd.Process.Pid != childPID {
		return false
	}
	c.stream.mu.Lock()
	defer c.stream.mu.Unlock()
	return c.stream.activeChildPIDs[eventKey] == childPID
}

func (c *Channel) terminateOwnedChild(
	ctx context.Context,
	eventKey string,
	cmd *exec.Cmd,
	childPID int,
	stdinCloser io.Closer,
	doneCh <-chan struct{},
) {
	if !c.isOwnedActiveChild(eventKey, cmd, childPID) {
		return
	}
	if stdinCloser != nil {
		_ = stdinCloser.Close()
	}
	// Always send SIGTERM first so `lark-cli event consume` can close its long connection cleanly.
	_ = cmd.Process.Signal(syscall.SIGTERM)
	_, _, _, grace := c.effectiveLeaseTiming()
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-doneCh:
		return
	case <-timer.C:
	}
	if c.isOwnedActiveChild(eventKey, cmd, childPID) {
		logger.Warn(ctx, "feishu lark-cli event consumer did not exit after SIGTERM grace window; forcing termination",
			zap.String("event_key", eventKey),
			zap.Int("child_pid", childPID),
		)
		_ = cmd.Process.Kill()
	}
}

func (c *Channel) startLeaseMonitor(
	ctx context.Context,
	eventKey string,
	cmd *exec.Cmd,
	childPID int,
	startedAt time.Time,
	lastActivityNano *atomic.Int64,
	stdinCloser io.Closer,
	doneCh <-chan struct{},
	rotated *atomic.Bool,
) {
	idleTimeout, maxAge, tickInterval, _ := c.effectiveLeaseTiming()
	if idleTimeout <= 0 && maxAge <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(tickInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-doneCh:
				return
			case <-ticker.C:
				if ctx.Err() != nil {
					return
				}
				now := time.Now().UTC()
				last := time.Unix(0, lastActivityNano.Load()).UTC()
				idleExpired := idleTimeout > 0 && now.Sub(last) >= idleTimeout
				ageExpired := maxAge > 0 && now.Sub(startedAt) >= maxAge
				if !idleExpired && !ageExpired {
					continue
				}
				reason := "max_age"
				if idleExpired {
					reason = "idle_timeout"
				}
				if c.isOwnedActiveChild(eventKey, cmd, childPID) {
					rotated.Store(true)
					c.recordStreamRotated(now)
					logger.Info(ctx, "rotating feishu lark-cli event stream lease via SIGTERM",
						zap.String("event_key", eventKey),
						zap.String("reason", reason),
						zap.Int("child_pid", childPID),
					)
					c.terminateOwnedChild(ctx, eventKey, cmd, childPID, stdinCloser, doneCh)
				}
				return
			}
		}
	}()
}

func (c *Channel) recordStreamReady(eventKey string, now time.Time) {
	if c == nil {
		return
	}
	c.stream.mu.Lock()
	defer c.stream.mu.Unlock()
	if c.stream.readyStreams == nil {
		c.stream.readyStreams = make(map[string]bool)
	}
	c.stream.readyStreams[eventKey] = true
	c.stream.authExpired = false
	c.stream.unhealthy = false
	c.stream.lastError = ""
	c.stream.lastActivityAt = now
	c.stream.updatedAt = now
}

func (c *Channel) recordStreamActivity(now time.Time) {
	if c == nil {
		return
	}
	c.stream.mu.Lock()
	defer c.stream.mu.Unlock()
	c.stream.lastActivityAt = now
	c.stream.updatedAt = now
}

func (c *Channel) recordStreamStderr(line string, now time.Time) {
	if c == nil {
		return
	}
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return
	}
	isAuth := IsAuthExpiredError(trimmed)
	lower := strings.ToLower(trimmed)
	isErrLine := isAuth ||
		strings.Contains(lower, "error") ||
		strings.Contains(lower, "failed") ||
		strings.Contains(lower, "fatal") ||
		strings.Contains(lower, "panic")
	if !isErrLine {
		return
	}
	sanitized := sanitizeStreamError(trimmed)
	c.stream.mu.Lock()
	defer c.stream.mu.Unlock()
	c.stream.lastError = sanitized
	c.stream.lastErrorAt = now
	c.stream.updatedAt = now
	if isAuth {
		c.stream.authExpired = true
		c.stream.unhealthy = true
	}
}

func (c *Channel) recordStreamExit(sawReady, rotated bool, exitErr error, now time.Time) {
	if c == nil || rotated {
		return
	}
	c.stream.mu.Lock()
	defer c.stream.mu.Unlock()
	c.stream.updatedAt = now
	if exitErr != nil {
		raw := exitErr.Error()
		if c.stream.lastError == "" || IsAuthExpiredError(raw) {
			c.stream.lastError = sanitizeStreamError(raw)
			c.stream.lastErrorAt = now
		}
		if IsAuthExpiredError(raw) {
			c.stream.authExpired = true
		}
		c.stream.unhealthy = true
		return
	}
	if !sawReady {
		c.stream.unhealthy = true
		if c.stream.lastError == "" {
			c.stream.lastError = "lark-cli event stream exited before becoming ready"
			c.stream.lastErrorAt = now
		}
	}
}

func (c *Channel) recordStreamRotated(now time.Time) {
	if c == nil {
		return
	}
	c.stream.mu.Lock()
	defer c.stream.mu.Unlock()
	c.stream.rotationCount++
	c.stream.lastRotatedAt = now
	c.stream.updatedAt = now
}

func (c *Channel) recordAuthCheckResult(state sdk.HealthState, detail string, now time.Time) {
	if c == nil {
		return
	}
	sanitized := sanitizeStreamError(detail)
	c.stream.mu.Lock()
	defer c.stream.mu.Unlock()
	c.stream.updatedAt = now
	switch state {
	case sdk.HealthHealthy:
		if !c.stream.authExpired {
			c.stream.unhealthy = false
			c.stream.lastError = ""
		}
	case sdk.HealthDanger:
		c.stream.unhealthy = true
		c.stream.lastError = sanitized
		c.stream.lastErrorAt = now
		if IsAuthExpiredError(detail) || strings.Contains(strings.ToLower(detail), "oauth") || strings.Contains(strings.ToLower(detail), "expired") {
			c.stream.authExpired = true
		}
	case sdk.HealthWarning:
		c.stream.unhealthy = true
		c.stream.lastError = sanitized
		c.stream.lastErrorAt = now
		if IsAuthExpiredError(detail) {
			c.stream.authExpired = true
		}
	}
}

// HealthSnapshot returns a thread-safe, secret-redacted snapshot of the Feishu stream health state.
func (c *Channel) HealthSnapshot() StreamHealthSnapshot {
	if c == nil {
		return StreamHealthSnapshot{
			Channel: "feishu",
			State:   sdk.HealthUnknown,
		}
	}
	c.stream.mu.Lock()
	defer c.stream.mu.Unlock()

	active := len(c.stream.activeChildPIDs)
	connected := len(c.stream.readyStreams) > 0

	state := sdk.HealthHealthy
	hint := ""
	switch {
	case c.stream.authExpired:
		state = sdk.HealthDanger
		hint = feishuAuthRefreshHint
	case c.stream.unhealthy:
		state = sdk.HealthWarning
		hint = feishuStreamRecoverHint
	case active == 0 && c.stream.updatedAt.IsZero():
		state = sdk.HealthUnknown
	}

	snap := StreamHealthSnapshot{
		Channel:       c.Name(),
		Connected:     connected,
		AuthExpired:   c.stream.authExpired,
		State:         state,
		LastError:     sanitizeStreamError(c.stream.lastError),
		ActionHint:    hint,
		ActiveStreams: active,
		RotationCount: c.stream.rotationCount,
	}
	if !c.stream.lastActivityAt.IsZero() {
		snap.LastActivityAt = c.stream.lastActivityAt.UTC().Format(time.RFC3339)
	}
	if !c.stream.lastErrorAt.IsZero() {
		snap.LastErrorAt = c.stream.lastErrorAt.UTC().Format(time.RFC3339)
	}
	if !c.stream.lastRotatedAt.IsZero() {
		snap.LastRotatedAt = c.stream.lastRotatedAt.UTC().Format(time.RFC3339)
	}
	if !c.stream.updatedAt.IsZero() {
		snap.UpdatedAt = c.stream.updatedAt.UTC().Format(time.RFC3339)
	}
	return snap
}
