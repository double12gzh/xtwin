package dingtalk

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	eventTypeReceiveAt     = "user_im_message_receive_at"
	eventTypeReceiveO2OAll = "user_im_message_receive_o2o_all"
	defaultLeaseCheckTick  = 15 * time.Second
	defaultLeaseTermGrace  = 3 * time.Second
)

// DefaultStreamEvents lists the 3 unified DingTalk stream topics consumed when ListenKind is empty or "at-me"
// without explicit Events,TargetChatID, or TargetUserID overrides.
var DefaultStreamEvents = []string{
	eventTypeReceiveAt,
	eventTypeReceiveO2OAll,
	eventTypeCardAction,
}

func (c *Channel) setLeaseTimingForTest(idle, maxAge, tick time.Duration) {
	c.stream.leaseMu.Lock()
	defer c.stream.leaseMu.Unlock()
	c.stream.idleOverride = idle
	c.stream.maxAgeOverride = maxAge
	c.stream.tickOverride = tick
}

func (c *Channel) effectiveLeaseTiming() (idle, maxAge, tick, grace time.Duration) {
	c.stream.leaseMu.Lock()
	idle = c.stream.idleOverride
	maxAge = c.stream.maxAgeOverride
	tick = c.stream.tickOverride
	grace = c.stream.graceOverride
	c.stream.leaseMu.Unlock()

	if idle == 0 {
		idle = c.cfg.StreamIdleTimeoutDuration()
	}
	if maxAge == 0 {
		maxAge = c.cfg.StreamMaxAgeDuration()
	}
	if tick <= 0 {
		tick = defaultLeaseCheckTick
	}
	if grace <= 0 {
		grace = defaultLeaseTermGrace
	}
	return idle, maxAge, tick, grace
}

func (c *Channel) terminateOwnedChild(ctx context.Context, cmd *exec.Cmd, childPID int, doneCh <-chan struct{}) {
	if cmd == nil || cmd.Process == nil || childPID <= 0 || cmd.Process.Pid != childPID || int(c.stream.activeChildPID.Load()) != childPID {
		return
	}
	// Always send SIGTERM first so `dws event consume` can cleanly unsubscribe.
	_ = cmd.Process.Signal(syscall.SIGTERM)
	_, _, _, grace := c.effectiveLeaseTiming()
	select {
	case <-doneCh:
		return
	case <-time.After(grace):
	}
	if cmd.Process != nil && cmd.Process.Pid == childPID && int(c.stream.activeChildPID.Load()) == childPID {
		logger.Warn(ctx, "dingtalk dws event consumer did not exit after SIGTERM grace window; forcing termination",
			zap.Int("child_pid", childPID),
		)
		_ = cmd.Process.Kill()
	}
}

func (c *Channel) startLeaseMonitor(
	ctx context.Context,
	cmd *exec.Cmd,
	childPID int,
	startedAt time.Time,
	lastActivityNano *atomic.Int64,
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
				// Strictly verify the child process belongs to THIS adapter instance and send SIGTERM (never SIGKILL first).
				if cmd.Process != nil && childPID > 0 && cmd.Process.Pid == childPID && int(c.stream.activeChildPID.Load()) == childPID {
					rotated.Store(true)
					logger.Info(ctx, "rotating dingtalk dws event stream lease via SIGTERM",
						zap.String("reason", reason),
						zap.Int("child_pid", childPID),
					)
					c.terminateOwnedChild(ctx, cmd, childPID, doneCh)
				}
				return
			}
		}
	}()
}

// InspectBusHealth checks `dws event status -f json` output for an external PID holding the account's consumer bus.
func InspectBusHealth(res map[string]any, selfPID, activeChildPID int) (detail, hint string, warn bool) {
	if len(res) == 0 {
		return "", "", false
	}
	containers := []map[string]any{res}
	if data := asJSONMap(res["data"]); len(data) > 0 {
		containers = append(containers, data)
	}
	if bus := asJSONMap(res["bus"]); len(bus) > 0 {
		containers = append(containers, bus)
	}

	const remediation = "stop external dws event consumer ('dws event status' / 'dws event stop') so only this XTwin instance consumes the stream"
	for _, m := range containers {
		if isTruthyBool(m["foreign_consumer_on_bus"]) || strings.EqualFold(anyToString(m["status"]), "foreign_consumer_on_bus") {
			return "foreign_consumer_on_bus detected on DingTalk stream bus", remediation, true
		}
		for _, listKey := range []string{"consumers", "local_consumers", "active_consumers"} {
			rawArr, ok := m[listKey].([]any)
			if !ok {
				continue
			}
			for _, elem := range rawArr {
				cm := asJSONMap(elem)
				if len(cm) == 0 {
					continue
				}
				st := strings.ToLower(strings.TrimSpace(anyToString(cm["status"])))
				if st == "stopped" || st == "deleted" || st == "exited" {
					continue
				}
				pid := parsePIDField(cm["pid"])
				if pid <= 0 || pid == selfPID || (activeChildPID > 0 && pid == activeChildPID) {
					continue
				}
				ppid := parsePIDField(firstNonEmptyAny(cm["ppid"], cm["parent_pid"], cm["parentPid"]))
				if ppid > 0 && ppid == selfPID {
					continue
				}
				evKey := firstNonEmptyString(cm["event_key"], cm["eventKey"], cm["subscribe_id"])
				if evKey != "" {
					return fmt.Sprintf("foreign_consumer_on_bus (pid=%d, event=%s)", pid, evKey), remediation, true
				}
				return fmt.Sprintf("foreign_consumer_on_bus (pid=%d)", pid), remediation, true
			}
		}
	}
	return "", "", false
}

type eventBusProbeKey struct{}

// WithEventBusProbe returns a context requesting live `dws event status -f json` bus contention inspection
// during Adapter.Health(ctx) even when channels.dingtalk.check_event_bus is false.
func WithEventBusProbe(ctx context.Context) context.Context {
	return context.WithValue(ctx, eventBusProbeKey{}, true)
}

func hasEventBusProbe(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(eventBusProbeKey{}).(bool)
	return v
}

func (c *Channel) inspectEventBusWarning(ctx context.Context) (sdk.HealthReport, bool) {
	if !c.cfg.CheckEventBus && !hasEventBusProbe(ctx) {
		return sdk.HealthReport{}, false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	statusArgs := []string{"event", "status", "--timeout", "3", "-f", "json"}
	statusArgs = appendProfileFlag(statusArgs, c.cfg.Profile)
	res, err := c.runJSON(probeCtx, statusArgs)
	if err != nil {
		return sdk.HealthReport{}, false
	}
	detail, hint, warn := InspectBusHealth(res, os.Getpid(), int(c.stream.activeChildPID.Load()))
	if !warn {
		return sdk.HealthReport{}, false
	}
	return sdk.HealthReport{
		Name:       c.Name(),
		Kind:       string(sdk.PluginKindChannel),
		State:      sdk.HealthWarning,
		Detail:     detail,
		ActionHint: hint,
	}, true
}

func parsePIDField(v any) int {
	s := anyToString(v)
	if s == "" {
		return 0
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func firstNonEmptyAny(vals ...any) any {
	for _, v := range vals {
		if v != nil && anyToString(v) != "" {
			return v
		}
	}
	return nil
}
