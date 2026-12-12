package sdk

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

// Registry stores L3 compile-time Go plugins registered without modifying XTwin core code.
type Registry struct {
	mu               sync.RWMutex
	executors        map[string]Executor
	hooks            map[string]Hook
	channels         map[string]Channel
	trackers         map[string]Tracker
	forges           map[string]Forge
	jobs             map[string]Job
	approvalHandlers map[string]ApprovalHandler
	dispatchPolicies map[string]DispatchPolicy
}

// NewRegistry creates an isolated Registry instance.
func NewRegistry() *Registry {
	return &Registry{
		executors:        make(map[string]Executor),
		hooks:            make(map[string]Hook),
		channels:         make(map[string]Channel),
		trackers:         make(map[string]Tracker),
		forges:           make(map[string]Forge),
		jobs:             make(map[string]Job),
		approvalHandlers: make(map[string]ApprovalHandler),
		dispatchPolicies: make(map[string]DispatchPolicy),
	}
}

var defaultRegistry = NewRegistry()

// DefaultRegistry returns the process-global L3 plugin registry.
func DefaultRegistry() *Registry {
	return defaultRegistry
}

// RegisterExecutor registers an Executor in r.
func (r *Registry) RegisterExecutor(exec Executor) error {
	if exec == nil {
		return fmt.Errorf("executor must not be nil")
	}
	name := strings.ToLower(strings.TrimSpace(exec.Name()))
	if name == "" {
		return fmt.Errorf("executor name must not be empty")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.executors[name]; exists {
		return fmt.Errorf("executor %q already registered", name)
	}
	r.executors[name] = exec
	return nil
}

// RegisterHook registers a Hook in r.
func (r *Registry) RegisterHook(h Hook) error {
	if h == nil {
		return fmt.Errorf("hook must not be nil")
	}
	name := strings.ToLower(strings.TrimSpace(h.Name()))
	if name == "" {
		return fmt.Errorf("hook name must not be empty")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.hooks[name]; exists {
		return fmt.Errorf("hook %q already registered", name)
	}
	r.hooks[name] = h
	return nil
}

// RegisterChannel registers a Channel in r.
func (r *Registry) RegisterChannel(ch Channel) error {
	if ch == nil {
		return fmt.Errorf("channel must not be nil")
	}
	name := strings.ToLower(strings.TrimSpace(ch.Name()))
	if name == "" {
		return fmt.Errorf("channel name must not be empty")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.channels[name]; exists {
		return fmt.Errorf("channel %q already registered", name)
	}
	r.channels[name] = ch
	return nil
}

// RegisterTracker registers a Tracker in r.
func (r *Registry) RegisterTracker(tr Tracker) error {
	if tr == nil {
		return fmt.Errorf("tracker must not be nil")
	}
	name := strings.ToLower(strings.TrimSpace(tr.Name()))
	if name == "" {
		return fmt.Errorf("tracker name must not be empty")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.trackers[name]; exists {
		return fmt.Errorf("tracker %q already registered", name)
	}
	r.trackers[name] = tr
	return nil
}

// RegisterForge registers a Forge in r.
func (r *Registry) RegisterForge(fg Forge) error {
	if fg == nil {
		return fmt.Errorf("forge must not be nil")
	}
	name := strings.ToLower(strings.TrimSpace(fg.Name()))
	if name == "" {
		return fmt.Errorf("forge name must not be empty")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.forges[name]; exists {
		return fmt.Errorf("forge %q already registered", name)
	}
	r.forges[name] = fg
	return nil
}

// RegisterJob registers a background Job in r.
func (r *Registry) RegisterJob(j Job) error {
	if j == nil {
		return fmt.Errorf("job must not be nil")
	}
	name := strings.ToLower(strings.TrimSpace(j.Name()))
	if name == "" {
		return fmt.Errorf("job name must not be empty")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.jobs[name]; exists {
		return fmt.Errorf("job %q already registered", name)
	}
	r.jobs[name] = j
	return nil
}

// RegisterApprovalHandler registers an ApprovalHandler in r.
func (r *Registry) RegisterApprovalHandler(h ApprovalHandler) error {
	if h == nil {
		return fmt.Errorf("approval handler must not be nil")
	}
	name := strings.ToLower(strings.TrimSpace(h.Name()))
	if name == "" {
		return fmt.Errorf("approval handler name must not be empty")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.approvalHandlers[name]; exists {
		return fmt.Errorf("approval handler %q already registered", name)
	}
	r.approvalHandlers[name] = h
	return nil
}

// RegisterDispatchPolicy registers a DispatchPolicy in r.
func (r *Registry) RegisterDispatchPolicy(p DispatchPolicy) error {
	if p == nil {
		return fmt.Errorf("dispatch policy must not be nil")
	}
	name := strings.ToLower(strings.TrimSpace(p.Name()))
	if name == "" {
		return fmt.Errorf("dispatch policy name must not be empty")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.dispatchPolicies[name]; exists {
		return fmt.Errorf("dispatch policy %q already registered", name)
	}
	r.dispatchPolicies[name] = p
	return nil
}

// ApprovalHandlers returns all registered ApprovalHandlers sorted by name.
func (r *Registry) ApprovalHandlers() []ApprovalHandler {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.approvalHandlers))
	for name := range r.approvalHandlers {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]ApprovalHandler, 0, len(names))
	for _, name := range names {
		out = append(out, r.approvalHandlers[name])
	}
	return out
}

// DispatchPolicies returns all registered DispatchPolicies sorted by name.
func (r *Registry) DispatchPolicies() []DispatchPolicy {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.dispatchPolicies))
	for name := range r.dispatchPolicies {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]DispatchPolicy, 0, len(names))
	for _, name := range names {
		out = append(out, r.dispatchPolicies[name])
	}
	return out
}

// Jobs returns all registered Jobs sorted by name.
func (r *Registry) Jobs() []Job {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.jobs))
	for name := range r.jobs {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]Job, 0, len(names))
	for _, name := range names {
		out = append(out, r.jobs[name])
	}
	return out
}

// Forge retrieves a registered Forge by name.
func (r *Registry) Forge(name string) (Forge, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	f, ok := r.forges[strings.ToLower(strings.TrimSpace(name))]
	return f, ok
}

// Forges returns all registered Forges sorted by name.
func (r *Registry) Forges() []Forge {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.forges))
	for name := range r.forges {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]Forge, 0, len(names))
	for _, name := range names {
		out = append(out, r.forges[name])
	}
	return out
}

// Executor retrieves a registered Executor by name.
func (r *Registry) Executor(name string) (Executor, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.executors[strings.ToLower(strings.TrimSpace(name))]
	return e, ok
}

// ResolveExecutor implements ExecutorResolver for Registry.
func (r *Registry) ResolveExecutor(name string) (Executor, bool) {
	return r.Executor(name)
}

// Hooks returns all registered Hooks sorted by name.
func (r *Registry) Hooks() []Hook {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.hooks))
	for name := range r.hooks {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]Hook, 0, len(names))
	for _, name := range names {
		out = append(out, r.hooks[name])
	}
	return out
}

// Executors returns all registered Executors sorted by name.
func (r *Registry) Executors() []Executor {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.executors))
	for name := range r.executors {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]Executor, 0, len(names))
	for _, name := range names {
		out = append(out, r.executors[name])
	}
	return out
}

// Channels returns all registered Channels sorted by name.
func (r *Registry) Channels() []Channel {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.channels))
	for name := range r.channels {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]Channel, 0, len(names))
	for _, name := range names {
		out = append(out, r.channels[name])
	}
	return out
}

// Trackers returns all registered Trackers sorted by name.
func (r *Registry) Trackers() []Tracker {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.trackers))
	for name := range r.trackers {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]Tracker, 0, len(names))
	for _, name := range names {
		out = append(out, r.trackers[name])
	}
	return out
}

// MustRegisterExecutor registers an Executor on DefaultRegistry and panics on error.
func MustRegisterExecutor(exec Executor) {
	if err := defaultRegistry.RegisterExecutor(exec); err != nil {
		panic(err)
	}
}

// MustRegisterHook registers a Hook on DefaultRegistry and panics on error.
func MustRegisterHook(h Hook) {
	if err := defaultRegistry.RegisterHook(h); err != nil {
		panic(err)
	}
}

// MustRegisterChannel registers a Channel on DefaultRegistry and panics on error.
func MustRegisterChannel(ch Channel) {
	if err := defaultRegistry.RegisterChannel(ch); err != nil {
		panic(err)
	}
}

// MustRegisterTracker registers a Tracker on DefaultRegistry and panics on error.
func MustRegisterTracker(tr Tracker) {
	if err := defaultRegistry.RegisterTracker(tr); err != nil {
		panic(err)
	}
}

// MustRegisterForge registers a Forge on DefaultRegistry and panics on error.
func MustRegisterForge(fg Forge) {
	if err := defaultRegistry.RegisterForge(fg); err != nil {
		panic(err)
	}
}

// MustRegisterJob registers a background Job on DefaultRegistry and panics on error.
func MustRegisterJob(j Job) {
	if err := defaultRegistry.RegisterJob(j); err != nil {
		panic(err)
	}
}

// MustRegisterApprovalHandler registers an ApprovalHandler on DefaultRegistry and panics on error.
func MustRegisterApprovalHandler(h ApprovalHandler) {
	if err := defaultRegistry.RegisterApprovalHandler(h); err != nil {
		panic(err)
	}
}

// MustRegisterDispatchPolicy registers a DispatchPolicy on DefaultRegistry and panics on error.
func MustRegisterDispatchPolicy(p DispatchPolicy) {
	if err := defaultRegistry.RegisterDispatchPolicy(p); err != nil {
		panic(err)
	}
}
