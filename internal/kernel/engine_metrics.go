package kernel

// MetricsSnapshot returns a zero-PII defensive copy of Engine runtime counters.
func (e *Engine) MetricsSnapshot() EngineMetricsSnapshot {
	if e == nil {
		return EngineMetricsSnapshot{}
	}
	e.metrics.mu.Lock()
	defer e.metrics.mu.Unlock()

	evCopy := make(map[EventMetricKey]int64, len(e.metrics.eventCounts))
	for k, v := range e.metrics.eventCounts {
		evCopy[k] = v
	}
	dropCopy := make(map[string]int64, len(e.metrics.admissionDrops))
	for k, v := range e.metrics.admissionDrops {
		dropCopy[k] = v
	}
	return EngineMetricsSnapshot{
		EventsByChannelStatus:  evCopy,
		AdmissionDropsByReason: dropCopy,
		ObserveShadowTotal:     e.metrics.observeShadow,
	}
}

// RecordObserveShadow increments Engine's observe-shadow runtime counter for external ingress shadow rollouts.
func (e *Engine) RecordObserveShadow() {
	e.recordObserveShadowMetric()
}

func (e *Engine) recordAdmissionDropMetric(reason string) {
	if e == nil {
		return
	}
	r := sanitizeAdmissionReason(reason)
	e.metrics.mu.Lock()
	if e.metrics.admissionDrops == nil {
		e.metrics.admissionDrops = make(map[string]int64)
	}
	e.metrics.admissionDrops[r]++
	e.metrics.mu.Unlock()
}

func (e *Engine) recordEventMetric(channel, status string) {
	if e == nil {
		return
	}
	key := EventMetricKey{
		Channel: sanitizeMetricChannel(channel),
		Status:  sanitizeMetricStatus(status),
	}
	e.metrics.mu.Lock()
	if e.metrics.eventCounts == nil {
		e.metrics.eventCounts = make(map[EventMetricKey]int64)
	}
	e.metrics.eventCounts[key]++
	e.metrics.mu.Unlock()
}

func (e *Engine) recordObserveShadowMetric() {
	if e == nil {
		return
	}
	e.metrics.mu.Lock()
	e.metrics.observeShadow++
	e.metrics.mu.Unlock()
}
