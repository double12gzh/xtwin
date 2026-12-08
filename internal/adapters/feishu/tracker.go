package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"sync"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// BaseTracker implements sdk.Tracker for Feishu Bitable / Smart Table via lark-cli.
type BaseTracker struct {
	cfg               config.FeishuBaseTrackerConfig
	bin               string
	execFn            ExecFunc
	limiterMu         sync.RWMutex
	subprocessLimiter sdk.SubprocessAcquireFunc
}

// NewBaseTracker constructs a Feishu Base sdk.Tracker.
func NewBaseTracker(cfg config.FeishuBaseTrackerConfig) *BaseTracker {
	bin, _ := ResolveNativeLarkCLI(cfg.CLIBin)
	return &BaseTracker{cfg: cfg, bin: bin}
}

// SetSubprocessLimiter configures a fallback OS subprocess slot limiter used when ctx carries none.
func (b *BaseTracker) SetSubprocessLimiter(fn sdk.SubprocessAcquireFunc) {
	if b == nil {
		return
	}
	b.limiterMu.Lock()
	b.subprocessLimiter = fn
	b.limiterMu.Unlock()
}

func (b *BaseTracker) withFallbackLimiter(ctx context.Context) context.Context {
	if b == nil || sdk.SubprocessLimiterFromContext(ctx) != nil {
		return ctx
	}
	b.limiterMu.RLock()
	fn := b.subprocessLimiter
	b.limiterMu.RUnlock()
	if fn != nil {
		return sdk.WithSubprocessLimiter(ctx, fn)
	}
	return ctx
}

// Name returns "feishu_base".
func (b *BaseTracker) Name() string { return "feishu_base" }

// SyncTask upserts a task record into the configured Feishu Base table.
// It honors optional field_mapping, select_fields, and status_mapping from config.yaml,
// and resolves an existing record_id from fields or via PollRecords lookup to update in place.
func (b *BaseTracker) SyncTask(ctx context.Context, taskID, status string, fields map[string]any) error {
	if strings.TrimSpace(b.cfg.BaseToken) == "" || strings.TrimSpace(b.cfg.TableID) == "" {
		return errcode.ErrConfigInvalid.
			WithMsg("feishu_base tracker requires base_token and table_id").
			WithHint("set trackers.feishu_base.base_token and table_id in config.yaml or .env")
	}

	recordID := extractRecordID(fields)
	if recordID == "" && strings.TrimSpace(taskID) != "" {
		foundID, err := b.findRecordID(ctx, taskID, extractScalar(fields[fieldKeyPRURL]))
		if err != nil {
			return err
		}
		recordID = foundID
	}

	payload := b.buildSyncPayload(taskID, status, recordID, fields)
	if len(payload) == 0 {
		return nil
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	args := []string{
		"base", "+record-upsert", "--as", "user",
		"--base-token", b.cfg.BaseToken,
		"--table-id", b.cfg.TableID,
	}
	if recordID != "" {
		args = append(args, "--record-id", recordID)
	}
	args = append(args, "--json", string(raw))
	_, err = runLarkJSON(b.withFallbackLimiter(ctx), b.bin, b.execFn, args, "")
	return err
}

// Health verifies Feishu Base configuration and lark-cli availability.
func (b *BaseTracker) Health(_ context.Context) sdk.HealthReport {
	if strings.TrimSpace(b.cfg.BaseToken) == "" || strings.TrimSpace(b.cfg.TableID) == "" {
		return sdk.HealthReport{
			Name:       b.Name(),
			Kind:       string(sdk.PluginKindTracker),
			State:      sdk.HealthWarning,
			Detail:     "base_token or table_id is not configured",
			ActionHint: "set trackers.feishu_base.base_token and table_id in config.yaml",
		}
	}
	if b.execFn == nil {
		if _, err := exec.LookPath(b.bin); err != nil {
			return sdk.HealthReport{
				Name:       b.Name(),
				Kind:       string(sdk.PluginKindTracker),
				State:      sdk.HealthDanger,
				Detail:     fmt.Sprintf("lark-cli binary %q not found", b.bin),
				ActionHint: "install @larksuite/cli",
			}
		}
	}
	return sdk.HealthReport{
		Name:   b.Name(),
		Kind:   string(sdk.PluginKindTracker),
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("configured for base=%s table=%s", b.cfg.BaseToken, b.cfg.TableID),
	}
}
