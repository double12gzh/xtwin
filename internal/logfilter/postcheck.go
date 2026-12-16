package logfilter

import (
	"context"
	"fmt"
	"strings"
	"time"
)

const (
	PostCheckStatusHealthy   = "healthy"
	PostCheckStatusUnhealthy = "unhealthy"
	PostCheckStatusUnknown   = "unknown"
)

// PodWaiting describes a container stuck in a waiting state.
type PodWaiting struct {
	Pod       string `json:"pod"`
	Namespace string `json:"namespace,omitempty"`
	Reason    string `json:"reason"`
}

// PodRestart describes a container with recent restart count spikes.
type PodRestart struct {
	Pod       string `json:"pod"`
	Namespace string `json:"namespace,omitempty"`
	Restarts  int    `json:"restarts"`
}

// PodStatus describes a pod that is currently not ready.
type PodStatus struct {
	Pod       string `json:"pod"`
	Namespace string `json:"namespace,omitempty"`
}

// ProbeObservation is the generic JSON contract emitted by any external post-check probe command.
type ProbeObservation struct {
	OK               *bool               `json:"ok,omitempty"`
	Error            string              `json:"error,omitempty"`
	DeployedVersions map[string][]string `json:"deployed_versions,omitempty"`
	ExpectedTargets  []string            `json:"expected_targets,omitempty"`
	WaitingPods      []PodWaiting        `json:"waiting_pods,omitempty"`
	RestartingPods   []PodRestart        `json:"restarting_pods,omitempty"`
	NotReadyPods     []PodStatus         `json:"not_ready_pods,omitempty"`
	RawLogs          []Entry             `json:"raw_logs,omitempty"`
	Checks           map[string]bool     `json:"checks,omitempty"`
	Errors           []string            `json:"errors,omitempty"`
}

// PostCheckSpec configures a 0-Token post-release health check run.
type PostCheckSpec struct {
	Service          string
	Env              string
	WindowMinutes    int
	RestartThreshold int
	ErrorThreshold   int
	MaxLogSamples    int
	WaitReady        time.Duration
	PollInterval     time.Duration
	Filter           *Filter
	ProbeFunc        func(ctx context.Context) (ProbeObservation, error)
	SleepFunc        func(ctx context.Context, d time.Duration) error
}

// PostCheckReport is the structured result of a 0-Token post-check evaluation.
type PostCheckReport struct {
	OK                 bool                `json:"ok"`
	Status             string              `json:"status"`
	Healthy            bool                `json:"healthy"`
	Silent             bool                `json:"silent"`
	Service            string              `json:"service,omitempty"`
	Env                string              `json:"env,omitempty"`
	WindowMinutes      int                 `json:"window_minutes"`
	CheckedAt          string              `json:"checked_at"`
	DeployedVersions   map[string][]string `json:"deployed_versions,omitempty"`
	WaitingPods        []PodWaiting        `json:"waiting_pods"`
	RestartingPods     []PodRestart        `json:"restarting_pods"`
	NotReadyPods       []PodStatus         `json:"not_ready_pods"`
	ErrorLogs          []Entry             `json:"error_logs"`
	Anomalies          []string            `json:"anomalies"`
	Errors             []string            `json:"errors"`
	WaitedReadySeconds int                 `json:"waited_ready_seconds,omitempty"`
	ReadinessPolls     int                 `json:"readiness_polls,omitempty"`
}

// EvaluateObservation evaluates a single ProbeObservation into a PostCheckReport.
func EvaluateObservation(spec PostCheckSpec, obs ProbeObservation, probeErr error) PostCheckReport {
	windowMin := spec.WindowMinutes
	if windowMin <= 0 {
		windowMin = 10
	}
	restartThresh := spec.RestartThreshold
	if restartThresh <= 0 {
		restartThresh = 1
	}
	errorThresh := spec.ErrorThreshold
	if errorThresh <= 0 {
		errorThresh = 1
	}
	filter := spec.Filter
	if filter == nil {
		filter, _ = New(nil)
	}

	errs := append([]string(nil), obs.Errors...)
	if probeErr != nil {
		errs = append(errs, probeErr.Error())
	}
	if strings.TrimSpace(obs.Error) != "" {
		errs = append(errs, strings.TrimSpace(obs.Error))
	}
	if obs.OK != nil && !*obs.OK && len(errs) == 0 {
		errs = append(errs, "probe returned ok=false")
	}

	waiting := make([]PodWaiting, 0, len(obs.WaitingPods))
	for _, wp := range obs.WaitingPods {
		if wp.Reason == "" || filter.IsFatalWaitingReason(wp.Reason) {
			waiting = append(waiting, wp)
		}
	}

	restarting := make([]PodRestart, 0, len(obs.RestartingPods))
	for _, rp := range obs.RestartingPods {
		if rp.Restarts >= restartThresh {
			restarting = append(restarting, rp)
		}
	}

	notReady := append([]PodStatus(nil), obs.NotReadyPods...)
	filteredLogs := filter.FilterEntries(obs.RawLogs, spec.MaxLogSamples)

	anomalies := make([]string, 0, len(waiting)+len(restarting)+len(notReady)+2)
	if len(obs.ExpectedTargets) > 0 {
		var missing []string
		for _, target := range obs.ExpectedTargets {
			if len(obs.DeployedVersions[target]) == 0 {
				missing = append(missing, target)
			}
		}
		if len(missing) > 0 {
			anomalies = append(anomalies, fmt.Sprintf("missing running instances for target(s): %s", strings.Join(missing, ", ")))
		}
	}
	for _, wp := range waiting {
		anomalies = append(anomalies, fmt.Sprintf("pod waiting %q (%s): %s", wp.Pod, wp.Namespace, wp.Reason))
	}
	for _, rp := range restarting {
		anomalies = append(anomalies, fmt.Sprintf("pod restarting %q (%s): %d restart(s) in %dm", rp.Pod, rp.Namespace, rp.Restarts, windowMin))
	}
	for _, np := range notReady {
		anomalies = append(anomalies, fmt.Sprintf("pod not ready %q (%s)", np.Pod, np.Namespace))
	}
	if len(filteredLogs) >= errorThresh {
		anomalies = append(anomalies, fmt.Sprintf("%d non-whitelisted error log pattern(s) in %dm", len(filteredLogs), windowMin))
	}

	status := PostCheckStatusHealthy
	switch {
	case len(errs) > 0:
		status = PostCheckStatusUnknown
	case len(anomalies) > 0:
		status = PostCheckStatusUnhealthy
	}
	healthy := status == PostCheckStatusHealthy

	if anomalies == nil {
		anomalies = []string{}
	}
	if errs == nil {
		errs = []string{}
	}
	if notReady == nil {
		notReady = []PodStatus{}
	}

	return PostCheckReport{
		OK:               len(errs) == 0,
		Status:           status,
		Healthy:          healthy,
		Silent:           healthy,
		Service:          strings.TrimSpace(spec.Service),
		Env:              strings.TrimSpace(spec.Env),
		WindowMinutes:    windowMin,
		CheckedAt:        time.Now().UTC().Format(time.RFC3339),
		DeployedVersions: obs.DeployedVersions,
		WaitingPods:      waiting,
		RestartingPods:   restarting,
		NotReadyPods:     notReady,
		ErrorLogs:        filteredLogs,
		Anomalies:        anomalies,
		Errors:           errs,
	}
}

func isTransientNotReadyOnly(rep PostCheckReport, errorThreshold int) bool {
	if errorThreshold <= 0 {
		errorThreshold = 1
	}
	if !rep.OK || rep.Healthy {
		return false
	}
	if len(rep.WaitingPods) > 0 || len(rep.RestartingPods) > 0 {
		return false
	}
	if len(rep.ErrorLogs) >= errorThreshold {
		return false
	}
	return len(rep.NotReadyPods) > 0 && len(rep.Anomalies) == len(rep.NotReadyPods)
}

// RunPostCheck executes ProbeFunc and optionally polls until WaitReady when only transient not-ready pods exist.
func RunPostCheck(ctx context.Context, spec PostCheckSpec) (PostCheckReport, error) {
	if spec.ProbeFunc == nil {
		return PostCheckReport{}, fmt.Errorf("post-check ProbeFunc is required")
	}
	sleepFn := spec.SleepFunc
	if sleepFn == nil {
		sleepFn = func(ctx context.Context, d time.Duration) error {
			timer := time.NewTimer(d)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return nil
			}
		}
	}
	pollInterval := spec.PollInterval
	if pollInterval <= 0 {
		pollInterval = 15 * time.Second
	}

	obs, err := spec.ProbeFunc(ctx)
	rep := EvaluateObservation(spec, obs, err)
	polls := 1
	var waited time.Duration

	for spec.WaitReady > 0 && waited < spec.WaitReady && isTransientNotReadyOnly(rep, spec.ErrorThreshold) {
		step := pollInterval
		if rem := spec.WaitReady - waited; step > rem {
			step = rem
		}
		if step <= 0 {
			break
		}
		if sErr := sleepFn(ctx, step); sErr != nil {
			rep.WaitedReadySeconds = int(waited.Seconds())
			rep.ReadinessPolls = polls
			return rep, sErr
		}
		waited += step
		polls++
		obs, err = spec.ProbeFunc(ctx)
		rep = EvaluateObservation(spec, obs, err)
	}

	if spec.WaitReady > 0 || waited > 0 {
		rep.WaitedReadySeconds = int(waited.Seconds())
		rep.ReadinessPolls = polls
	}
	return rep, nil
}
