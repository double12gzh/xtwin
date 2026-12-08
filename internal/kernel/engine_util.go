package kernel

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func buildKBRetrievalQuery(routeBody, quotedText, ocrPlain, untrustedFallback string) string {
	ocr := strings.TrimSpace(ocrPlain)
	if ocr == "" {
		return untrustedFallback
	}
	var parts []string
	if cleanBody := strings.TrimSpace(routeBody); cleanBody != "" && cleanBody != sdk.PlaceholderImageAttachment {
		parts = append(parts, cleanBody)
	}
	if q := strings.TrimSpace(quotedText); q != "" {
		parts = append(parts, q)
	}
	parts = append(parts, ocr)
	return strings.Join(parts, "\n")
}

func composeUntrustedWithQuoted(untrustedPayload, body, quoted string, extraContext ...string) string {
	base := guard.NonEmpty(untrustedPayload, body)
	var sections []string
	if len(extraContext) > 0 {
		if cw := strings.TrimSpace(extraContext[0]); cw != "" && !strings.Contains(base, cw) {
			sections = append(sections, "[Recent Group Context]\n"+cw)
		}
	}
	if q := strings.TrimSpace(quoted); q != "" && !strings.Contains(base, q) {
		sections = append(sections, "[Quoted Context]\n"+q)
	}
	if len(sections) == 0 {
		return base
	}
	sections = append(sections, "[Message]\n"+base)
	return strings.Join(sections, "\n\n")
}

func mergeMap(dst, extra map[string]string) {
	for k, v := range extra {
		if trimmed := strings.TrimSpace(k); trimmed != "" && trimmed != guard.MetaTrustedControlPlane {
			dst[k] = v
		}
	}
}

func cloneMap(src map[string]string) map[string]string {
	out := make(map[string]string, len(src)+4)
	for k, v := range src {
		out[k] = v
	}
	return out
}

func archiveOversizedResource(ctx context.Context, dataDir, resID, raw string) (string, bool) {
	if strings.TrimSpace(dataDir) == "" || strings.TrimSpace(resID) == "" {
		return "", false
	}
	archiveDir := filepath.Clean(filepath.Join(dataDir, "resources"))
	if dirInfo, statErr := os.Lstat(archiveDir); statErr == nil && dirInfo.Mode()&os.ModeSymlink != 0 {
		logger.Warn(ctx, "refusing to archive resource inside symlinked resources directory")
		return "", false
	}
	if mkErr := os.MkdirAll(archiveDir, 0o750); mkErr != nil {
		logger.Warn(ctx, "failed to create admission archive directory", zap.Error(mkErr))
		return "", false
	}
	archivePath := filepath.Join(archiveDir, resID+".txt")
	if filepath.Dir(archivePath) != archiveDir {
		return "", false
	}
	if fi, statErr := os.Lstat(archivePath); statErr == nil && (fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular()) {
		logger.Warn(ctx, "refusing to overwrite non-regular resource archive file")
		return "", false
	}
	if writeErr := os.WriteFile(archivePath, []byte(raw), 0o600); writeErr != nil {
		logger.Warn(ctx, "failed to archive oversized admission text", zap.Error(writeErr))
		return "", false
	}
	return archivePath, true
}

func dedupFallbackKey(channel, id string) string {
	ch := strings.TrimSpace(channel)
	if ch == "" {
		ch = "default"
	}
	return ch + ":" + strings.TrimSpace(id)
}

func sanitizeAdmissionReason(reason string) string {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "empty_message", "pure_ack", "pure_cc", "deferred_provide", "exclusive_thread", "stage2_ignore", "min_length", "ignore_pattern":
		return strings.ToLower(strings.TrimSpace(reason))
	default:
		return metricOtherLabel
	}
}

func sanitizeMetricStatus(st string) string {
	switch strings.ToLower(strings.TrimSpace(st)) {
	case "ok", intake.RouteModeControl, metricStatusPendingApproval, metricStatusGateBlocked, intake.AdmissionDecisionIgnored, metricStatusDuplicate, defaultShortCircuitStatus, intake.AdmissionDecisionObserveShadow, metricStatusDenied, metricStatusError, intake.MetricStatusCoalesced:
		return strings.ToLower(strings.TrimSpace(st))
	default:
		return metricOtherLabel
	}
}

func sanitizeMetricChannel(ch string) string {
	lower := strings.ToLower(strings.TrimSpace(ch))
	if lower == "" {
		return intake.RouteModeDefault
	}
	if reMetricChannelLabel.MatchString(lower) {
		return lower
	}
	return metricOtherLabel
}

// ErrEventInFlight indicates an inbound event is currently being processed by another active worker.
var ErrEventInFlight = errcode.ErrSlotLocked.WithMsg("inbound event is currently in flight")

// EventMetricKey identifies a low-cardinality (channel, status) runtime counter bucket.
type EventMetricKey struct {
	Channel string
	Status  string
}

// reMetricChannelLabel validates channel metric labels as short lowercase identifiers.
var reMetricChannelLabel = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

const outboxSentOKJSON = `{"sent":true}`
