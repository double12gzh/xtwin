package web

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/store"
)

type httpMetricKey struct {
	Method string
	Route  string
	Status string
}

type statusCaptureWriter struct {
	http.ResponseWriter
	status int
}

func (s *Server) checkStoreHealthCached(ctx context.Context) bool {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()

	now := time.Now()
	if !s.healthCheckedAt.IsZero() && now.Sub(s.healthCheckedAt) < healthzCacheTTL {
		return s.healthOK
	}

	probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	_, err := s.opts.Store.GetGateState(probeCtx)
	healthy := err == nil

	s.healthCheckedAt = time.Now()
	s.healthOK = healthy
	return healthy
}

func (s *Server) expireHealthCacheForTest() {
	s.healthMu.Lock()
	s.healthCheckedAt = time.Time{}
	s.healthMu.Unlock()
}

func (s *Server) httpMetricsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusCaptureWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		durMS := float64(time.Since(start).Microseconds()) / 1000.0
		key := httpMetricKey{
			Method: sanitizeHTTPMethod(r.Method),
			Route:  classifyMetricRoute(r.URL.Path),
			Status: strconv.Itoa(sw.status),
		}
		s.metricsMu.Lock()
		s.httpRequests[key]++
		s.httpLatencies[s.httpLatencyIdx] = durMS
		s.httpLatencyIdx = (s.httpLatencyIdx + 1) % httpLatencyRingSize
		if s.httpLatencyCount < httpLatencyRingSize {
			s.httpLatencyCount++
		}
		s.metricsMu.Unlock()
	})
}

func (s *Server) snapshotHTTPMetrics() map[httpMetricKey]int64 {
	s.metricsMu.Lock()
	defer s.metricsMu.Unlock()
	out := make(map[httpMetricKey]int64, len(s.httpRequests))
	for k, v := range s.httpRequests {
		out[k] = v
	}
	return out
}

func (s *Server) snapshotHTTPLatencyQuantiles() (p50MS, p95MS float64) {
	s.metricsMu.Lock()
	n := s.httpLatencyCount
	if n == 0 {
		s.metricsMu.Unlock()
		return 0, 0
	}
	samples := make([]float64, n)
	copy(samples, s.httpLatencies[:n])
	s.metricsMu.Unlock()

	sort.Float64s(samples)
	idx50 := (50*n + 99) / 100
	if idx50 < 1 {
		idx50 = 1
	}
	idx95 := (95*n + 99) / 100
	if idx95 < 1 {
		idx95 = 1
	}
	return samples[idx50-1], samples[idx95-1]
}

func sanitizeHTTPMethod(m string) string {
	switch strings.ToUpper(strings.TrimSpace(m)) {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodHead, http.MethodOptions:
		return strings.ToUpper(strings.TrimSpace(m))
	default:
		return metricOtherValue
	}
}

func classifyMetricRoute(rawPath string) string {
	switch rawPath {
	case "/", routeHealthz, routeConsoleLogin, routeMetrics,
		"/api/overview", "/api/doctor", "/api/chat", "/api/gate",
		"/api/approvals", "/api/usage", "/api/security/scan", "/api/audit", "/api/jobs",
		routeV1Effects, routeV1Deferred, "/api/v1/deferred/replay",
		routeV1ScheduledActions, routeV1Tasks,
		routeV1KBSearch, routeV1KBSync, routeV1KBLint, routeV1KBDrafts, routeV1KBNotes,
		routeV1RuntimeDrain:
		return rawPath
	}
	switch {
	case strings.HasPrefix(rawPath, "/act/"):
		return "/act/{token}"
	case strings.HasPrefix(rawPath, "/api/v1/webhooks/"):
		return "/api/v1/webhooks/{source}"
	case strings.HasPrefix(rawPath, "/api/approvals/") && strings.HasSuffix(rawPath, "/decide"):
		return "/api/approvals/decide"
	case strings.HasPrefix(rawPath, "/api/jobs/") && strings.HasSuffix(rawPath, "/run"):
		return "/api/jobs/run"
	case strings.HasPrefix(rawPath, "/api/v1/effects/") && strings.HasSuffix(rawPath, "/reconcile"):
		return "/api/v1/effects/reconcile"
	case strings.HasPrefix(rawPath, "/api/v1/scheduled-actions/") && strings.HasSuffix(rawPath, "/cancel"):
		return "/api/v1/scheduled-actions/cancel"
	case strings.HasPrefix(rawPath, "/api/v1/why/"):
		return "/api/v1/why/{ref}"
	case rawPath == "/api/v1/route/dry-run":
		return "/api/v1/route/dry-run"
	case strings.HasPrefix(rawPath, "/api/"):
		return "/api/other"
	default:
		return "/static"
	}
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	snap, err := s.opts.Store.ReadWebMetrics(ctx)
	if err != nil {
		writeFail(ctx, w, http.StatusInternalServerError, err)
		return
	}
	engSnap := s.opts.Engine.MetricsSnapshot()
	httpSnap := s.snapshotHTTPMetrics()

	var b strings.Builder
	b.WriteString("# HELP xtwin_web_requests_total Total HTTP requests handled by the embedded Web Console.\n")
	b.WriteString("# TYPE xtwin_web_requests_total counter\n")
	httpKeys := make([]httpMetricKey, 0, len(httpSnap))
	for k := range httpSnap {
		httpKeys = append(httpKeys, k)
	}
	sort.Slice(httpKeys, func(i, j int) bool {
		if httpKeys[i].Method != httpKeys[j].Method {
			return httpKeys[i].Method < httpKeys[j].Method
		}
		if httpKeys[i].Route != httpKeys[j].Route {
			return httpKeys[i].Route < httpKeys[j].Route
		}
		return httpKeys[i].Status < httpKeys[j].Status
	})
	for _, k := range httpKeys {
		fmt.Fprintf(&b, "xtwin_web_requests_total{method=%q,route=%q,status=%q} %d\n", k.Method, k.Route, k.Status, httpSnap[k])
	}

	b.WriteString("# HELP xtwin_events_total Total inbound events processed by the kernel.\n")
	b.WriteString("# TYPE xtwin_events_total counter\n")
	if len(engSnap.EventsByChannelStatus) == 0 {
		b.WriteString("xtwin_events_total{channel=\"default\",status=\"ok\"} 0\n")
	} else {
		evKeys := make([]kernel.EventMetricKey, 0, len(engSnap.EventsByChannelStatus))
		for k := range engSnap.EventsByChannelStatus {
			evKeys = append(evKeys, k)
		}
		sort.Slice(evKeys, func(i, j int) bool {
			if evKeys[i].Channel != evKeys[j].Channel {
				return evKeys[i].Channel < evKeys[j].Channel
			}
			return evKeys[i].Status < evKeys[j].Status
		})
		for _, k := range evKeys {
			fmt.Fprintf(&b, "xtwin_events_total{channel=%q,status=%q} %d\n", sanitizePromLabel(k.Channel), sanitizePromLabel(k.Status), engSnap.EventsByChannelStatus[k])
		}
	}

	b.WriteString("# HELP xtwin_admission_drops_total Total inbound events dropped by Stage-1 admission filter.\n")
	b.WriteString("# TYPE xtwin_admission_drops_total counter\n")
	var auditAdmissionIgnored int64
	var auditObserveShadow int64
	for _, ac := range snap.AuditCounts {
		switch ac.Action {
		case "event.admission_ignored":
			auditAdmissionIgnored += ac.Count
		case "event.observe_shadow":
			auditObserveShadow += ac.Count
		}
	}
	reasons := []string{"empty_message", "ignore_pattern", "min_length", "pure_ack"}
	for _, reason := range reasons {
		fmt.Fprintf(&b, "xtwin_admission_drops_total{reason=%q} %d\n", reason, engSnap.AdmissionDropsByReason[reason])
	}
	if extra := engSnap.AdmissionDropsByReason[metricOtherValue]; extra > 0 {
		fmt.Fprintf(&b, "xtwin_admission_drops_total{reason=%q} %d\n", metricOtherValue, extra)
	}

	b.WriteString("# HELP xtwin_admission_ignored_total Total Stage-1 admission ignored events recorded in audit_logs.\n")
	b.WriteString("# TYPE xtwin_admission_ignored_total counter\n")
	fmt.Fprintf(&b, "xtwin_admission_ignored_total %d\n", auditAdmissionIgnored)

	observeTotal := engSnap.ObserveShadowTotal
	if auditObserveShadow > observeTotal {
		observeTotal = auditObserveShadow
	}
	b.WriteString("# HELP xtwin_admission_observe_shadow_total Total events intercepted in observe shadow mode.\n")
	b.WriteString("# TYPE xtwin_admission_observe_shadow_total counter\n")
	fmt.Fprintf(&b, "xtwin_admission_observe_shadow_total %d\n", observeTotal)

	b.WriteString("# HELP xtwin_audit_events_total Persisted audit event counts grouped strictly by action and status.\n")
	b.WriteString("# TYPE xtwin_audit_events_total counter\n")
	for _, ac := range snap.AuditCounts {
		fmt.Fprintf(&b, "xtwin_audit_events_total{action=%q,status=%q} %d\n", sanitizePromLabel(ac.Action), sanitizePromLabel(ac.Status), ac.Count)
	}

	b.WriteString("# HELP xtwin_outbox_effects Current Outbox ledger effect counts by status.\n")
	b.WriteString("# TYPE xtwin_outbox_effects gauge\n")
	statuses := []string{
		store.EffectStatusPending,
		store.EffectStatusRunning,
		store.EffectStatusSucceeded,
		store.EffectStatusUnknown,
		store.EffectStatusDropped,
	}
	for _, st := range statuses {
		fmt.Fprintf(&b, "xtwin_outbox_effects{status=%q} %d\n", st, snap.EffectsByStatus[st])
	}

	b.WriteString("# HELP xtwin_outbox_unknown_effects Current number of Outbox effects in unknown state.\n")
	b.WriteString("# TYPE xtwin_outbox_unknown_effects gauge\n")
	fmt.Fprintf(&b, "xtwin_outbox_unknown_effects %d\n", snap.OutboxUnknownCount)

	b.WriteString("# HELP xtwin_outbox_unknown_oldest_age_seconds Age in seconds of the oldest unknown Outbox effect.\n")
	b.WriteString("# TYPE xtwin_outbox_unknown_oldest_age_seconds gauge\n")
	fmt.Fprintf(&b, "xtwin_outbox_unknown_oldest_age_seconds %.3f\n", snap.OutboxUnknownOldestAgeSec)

	b.WriteString("# HELP xtwin_deferred_events_pending Current number of pending unexpired deferred events.\n")
	b.WriteString("# TYPE xtwin_deferred_events_pending gauge\n")
	fmt.Fprintf(&b, "xtwin_deferred_events_pending %d\n", snap.DeferredPending)

	b.WriteString("# HELP xtwin_deferred_events_oldest_age_seconds Age in seconds of the oldest pending deferred event.\n")
	b.WriteString("# TYPE xtwin_deferred_events_oldest_age_seconds gauge\n")
	fmt.Fprintf(&b, "xtwin_deferred_events_oldest_age_seconds %.3f\n", snap.DeferredOldestAgeSec)

	b.WriteString("# HELP xtwin_kb_notes_total Total indexed knowledge base notes.\n")
	b.WriteString("# TYPE xtwin_kb_notes_total gauge\n")
	fmt.Fprintf(&b, "xtwin_kb_notes_total %d\n", snap.KBNotesTotal)

	b.WriteString("# HELP xtwin_kb_search_queries_total Total knowledge base search queries recorded in telemetry.\n")
	b.WriteString("# TYPE xtwin_kb_search_queries_total counter\n")
	fmt.Fprintf(&b, "xtwin_kb_search_queries_total %d\n", snap.KBSearchQueriesTotal)

	b.WriteString("# HELP xtwin_kb_search_hits_total Total knowledge base note hits recorded in telemetry.\n")
	b.WriteString("# TYPE xtwin_kb_search_hits_total counter\n")
	fmt.Fprintf(&b, "xtwin_kb_search_hits_total %d\n", snap.KBSearchHitsTotal)

	p50MS, p95MS := s.snapshotHTTPLatencyQuantiles()
	b.WriteString("# HELP http_request_duration_p50_ms Median (p50) HTTP request duration in milliseconds over the recent ring buffer.\n")
	b.WriteString("# TYPE http_request_duration_p50_ms gauge\n")
	fmt.Fprintf(&b, "http_request_duration_p50_ms %.3f\n", p50MS)

	b.WriteString("# HELP http_request_duration_p95_ms 95th percentile (p95) HTTP request duration in milliseconds over the recent ring buffer.\n")
	b.WriteString("# TYPE http_request_duration_p95_ms gauge\n")
	fmt.Fprintf(&b, "http_request_duration_p95_ms %.3f\n", p95MS)

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, b.String())
}

func sanitizePromLabel(raw string) string {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" || len(trimmed) > 48 {
		return metricOtherValue
	}
	for _, r := range trimmed {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '.' && r != '-' {
			return metricOtherValue
		}
	}
	return trimmed
}
