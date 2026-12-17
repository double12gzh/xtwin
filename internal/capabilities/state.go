// Package capabilities provides XTwin's unified 4-state capability catalog and host prerequisite probe engine.
package capabilities

import "strings"

// Group categorizes a capability into one of XTwin's five architectural domains.
type Group string

// Canonical capability group identifiers.
const (
	GroupExecutors    Group = "executors"
	GroupChannels     Group = "channels"
	GroupKnowledge    Group = "knowledge"
	GroupIntegrations Group = "integrations"
	GroupGovernance   Group = "governance"
)

// AllGroups returns the five capability groups in canonical display order.
func AllGroups() []Group {
	return []Group{
		GroupExecutors,
		GroupChannels,
		GroupKnowledge,
		GroupIntegrations,
		GroupGovernance,
	}
}

// State represents one of XTwin's four explicit capability lifecycle states.
type State string

// Canonical 4-state capability lifecycle values.
const (
	StateEnabled            State = "enabled"
	StateReady              State = "ready"
	StateMissingPrereq      State = "missing_prereq"
	StateExplicitlyDisabled State = "explicitly_disabled"
)

// Spec describes one static capability entry in XTwin's unified catalog.
type Spec struct {
	ID             string   `json:"id"`
	Group          Group    `json:"group"`
	Name           string   `json:"name"`
	ValueSummary   string   `json:"value_summary"`
	RequiredCLIs   []string `json:"required_clis,omitempty"`
	AnyOfCLIs      []string `json:"any_of_clis,omitempty"`
	RequiredEnv    []string `json:"required_env,omitempty"`
	AnyOfEnv       []string `json:"any_of_env,omitempty"`
	InstallHint    string   `json:"install_hint,omitempty"`
	ConfigPathHint string   `json:"config_path_hint,omitempty"`
	HotReloadable  bool     `json:"hot_reloadable,omitempty"`
}

// Clone returns a deep copy of Spec so callers cannot mutate catalog definitions.
func (s Spec) Clone() Spec {
	out := s
	out.RequiredCLIs = cloneStrings(s.RequiredCLIs)
	out.AnyOfCLIs = cloneStrings(s.AnyOfCLIs)
	out.RequiredEnv = cloneStrings(s.RequiredEnv)
	out.AnyOfEnv = cloneStrings(s.AnyOfEnv)
	return out
}

// Status captures the probed 4-state evaluation of one capability.
// Secret values are never stored; EnvPresent records only variable names and boolean presence.
type Status struct {
	ID             string          `json:"id"`
	Group          Group           `json:"group"`
	Name           string          `json:"name"`
	State          State           `json:"state"`
	Healthy        bool            `json:"healthy"`
	HealthDetail   string          `json:"health_detail,omitempty"`
	ValueSummary   string          `json:"value_summary"`
	DetectedCLIs   map[string]bool `json:"detected_clis,omitempty"`
	EnvPresent     map[string]bool `json:"env_present,omitempty"`
	MissingCLIs    []string        `json:"missing_clis,omitempty"`
	MissingEnvVars []string        `json:"missing_env_vars,omitempty"`
	InstallHint    string          `json:"install_hint,omitempty"`
	ConfigPathHint string          `json:"config_path_hint,omitempty"`
	HotReloadable  bool            `json:"hot_reloadable,omitempty"`
}

// Summary aggregates capability counts across the four explicit states and active health.
type Summary struct {
	Total              int `json:"total"`
	Enabled            int `json:"enabled"`
	EnabledHealthy     int `json:"enabled_healthy"`
	EnabledUnhealthy   int `json:"enabled_unhealthy"`
	Ready              int `json:"ready"`
	MissingPrereq      int `json:"missing_prereq"`
	ExplicitlyDisabled int `json:"explicitly_disabled"`
}

// Report is the full deterministic output produced by Probe.
type Report struct {
	Workspace    string             `json:"workspace,omitempty"`
	Capabilities []Status           `json:"capabilities"`
	ByGroup      map[Group][]Status `json:"by_group"`
	Summary      Summary            `json:"summary"`
}

// Find looks up a probed capability status by ID (trimmed, case-insensitive).
func (r Report) Find(id string) (Status, bool) {
	needle := strings.ToLower(strings.TrimSpace(id))
	if needle == "" {
		return Status{}, false
	}
	for _, st := range r.Capabilities {
		if strings.EqualFold(st.ID, needle) {
			return st, true
		}
	}
	return Status{}, false
}

// FilterByGroup returns all probed capability statuses belonging to group in catalog order.
func (r Report) FilterByGroup(group Group) []Status {
	items := r.ByGroup[group]
	if len(items) == 0 {
		return nil
	}
	out := make([]Status, len(items))
	copy(out, items)
	return out
}

// FilterByState returns all probed capability statuses currently in state in catalog order.
func (r Report) FilterByState(state State) []Status {
	out := make([]Status, 0, len(r.Capabilities))
	for _, st := range r.Capabilities {
		if st.State == state {
			out = append(out, st)
		}
	}
	return out
}

func cloneStrings(src []string) []string {
	if len(src) == 0 {
		return nil
	}
	dst := make([]string, len(src))
	copy(dst, src)
	return dst
}
