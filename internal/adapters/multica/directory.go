package multica

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const defaultDirectoryTTL = 5 * time.Minute

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// IsPreWriteRejection reports whether err is a deterministic pre-write rejection
// (tagged with errcode.ErrEffectRejected so Outbox records dropped instead of unknown).
func IsPreWriteRejection(err error) bool {
	return errors.Is(err, errcode.ErrEffectRejected)
}

func preWriteRejectErr(msg, hint string, cause error) error {
	e := errcode.ErrEffectRejected.WithMsg(logger.RedactSecrets(strings.TrimSpace(msg)))
	if strings.TrimSpace(hint) != "" {
		e = e.WithHint(strings.TrimSpace(hint))
	}
	if cause != nil {
		e = e.Wrap(cause)
	}
	return e
}

type directorySnapshot struct {
	expiresAt      time.Time
	byName         map[string]string
	byRoleKey      map[string]string
	byPreviousName map[string]string
	byLowerName    map[string]string
	byLowerRoleKey map[string]string
	byLowerPrev    map[string]string
	idToName       map[string]string
}

type agentDirectory struct {
	mu    sync.Mutex
	ttl   time.Duration
	nowFn func() time.Time
	cache *directorySnapshot
}

func newAgentDirectory(ttl time.Duration) *agentDirectory {
	if ttl <= 0 {
		ttl = defaultDirectoryTTL
	}
	return &agentDirectory{
		ttl:   ttl,
		nowFn: time.Now,
	}
}

func (d *agentDirectory) setTTL(ttl time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if ttl <= 0 {
		ttl = defaultDirectoryTTL
	}
	d.ttl = ttl
	d.cache = nil
}

func (d *agentDirectory) lookupNameByID(id string) string {
	clean := strings.TrimSpace(id)
	if clean == "" {
		return ""
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cache == nil {
		return ""
	}
	return d.cache.idToName[clean]
}

// ResolveAgentID resolves a Multica agent reference (UUID, name, role_key, or previous_name)
// to a canonical Agent UUID using a TTL-cached `multica agent list --output json` snapshot.
// Resolution failures return a deterministic pre-write rejection (errcode.ErrEffectRejected).
func (e *Executor) ResolveAgentID(ctx context.Context, ref string) (string, error) {
	clean := strings.TrimSpace(ref)
	if clean == "" {
		return "", preWriteRejectErr(
			"multica target agent reference is empty",
			"configure a valid agent name, role_key, or UUID before dispatching",
			nil,
		)
	}
	if uuidPattern.MatchString(clean) {
		return strings.ToLower(clean), nil
	}

	dir := e.ensureDirectory()
	if id, ok := dir.lookupCached(clean); ok {
		return id, nil
	}

	args := e.appendScopeFlags([]string{cmdAgent, "list"})
	args = append(args, flagOutput, outputJSON)
	stdout, stderr, err := e.runCLI(ctx, args)
	if err != nil {
		detail := cliErrorDetail(stdout, stderr, err)
		return "", preWriteRejectErr(
			fmt.Sprintf("multica agent directory lookup failed before write: %s", detail),
			"verify multica CLI connectivity and workspace_id/profile before retrying",
			err,
		)
	}

	agents, parseErr := parseAgentListJSON(stdout)
	if parseErr != nil {
		return "", preWriteRejectErr(
			fmt.Sprintf("failed parsing multica agent directory JSON: %s", parseErr.Error()),
			"verify multica agent list --output json returns valid JSON",
			parseErr,
		)
	}

	snap := buildDirectorySnapshot(agents, dir.now().Add(dir.currentTTL()))
	dir.storeSnapshot(snap)

	if id, ok := snap.match(clean); ok {
		return id, nil
	}
	return "", preWriteRejectErr(
		fmt.Sprintf("multica agent %q not found in workspace directory", clean),
		"check agent name, role_key, or previous_names via 'multica agent list --output json'",
		nil,
	)
}

func (e *Executor) ensureDirectory() *agentDirectory {
	e.dirOnce.Do(func() {
		if e.dir == nil {
			e.dir = newAgentDirectory(defaultDirectoryTTL)
		}
	})
	return e.dir
}

func (d *agentDirectory) now() time.Time {
	d.mu.Lock()
	fn := d.nowFn
	d.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

func (d *agentDirectory) currentTTL() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ttl <= 0 {
		return defaultDirectoryTTL
	}
	return d.ttl
}

func (d *agentDirectory) lookupCached(ref string) (string, bool) {
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cache == nil || !now.Before(d.cache.expiresAt) {
		return "", false
	}
	return d.cache.match(ref)
}

func (d *agentDirectory) storeSnapshot(snap *directorySnapshot) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cache = snap
}

func (s *directorySnapshot) match(ref string) (string, bool) {
	if s == nil {
		return "", false
	}
	if id := s.byName[ref]; id != "" {
		return id, true
	}
	if id := s.byRoleKey[ref]; id != "" {
		return id, true
	}
	if id := s.byPreviousName[ref]; id != "" {
		return id, true
	}
	low := strings.ToLower(ref)
	if id := s.byLowerName[low]; id != "" {
		return id, true
	}
	if id := s.byLowerRoleKey[low]; id != "" {
		return id, true
	}
	if id := s.byLowerPrev[low]; id != "" {
		return id, true
	}
	return "", false
}

type directoryAgent struct {
	ID            string
	Name          string
	RoleKey       string
	PreviousNames []string
	Archived      bool
}

func parseAgentListJSON(raw string) ([]directoryAgent, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var items []map[string]any
	if strings.HasPrefix(trimmed, "[") {
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			return nil, err
		}
	} else {
		var envelope map[string]any
		if err := json.Unmarshal([]byte(trimmed), &envelope); err != nil {
			return nil, err
		}
		items = extractObjectSlice(envelope, "agents", "items", "data")
	}

	out := make([]directoryAgent, 0, len(items))
	for _, item := range items {
		if item == nil {
			continue
		}
		id := mapString(item, "id", "agent_id")
		if id == "" {
			continue
		}
		archived := isArchivedEntry(item)
		roleKey := mapString(item, "role_key", "roleKey")
		if roleKey == "" {
			if md, ok := item["metadata"].(map[string]any); ok {
				roleKey = mapString(md, "role_key", "roleKey")
			}
		}
		prevNames := extractStringSliceField(item, "previous_names", "previousNames", "aliases")
		if md, ok := item["metadata"].(map[string]any); ok {
			prevNames = append(prevNames, extractStringSliceField(md, "previous_names", "previousNames", "aliases")...)
		}
		out = append(out, directoryAgent{
			ID:            id,
			Name:          mapString(item, "name", "display_name"),
			RoleKey:       roleKey,
			PreviousNames: prevNames,
			Archived:      archived,
		})
	}
	return out, nil
}

func buildDirectorySnapshot(agents []directoryAgent, expiresAt time.Time) *directorySnapshot {
	snap := &directorySnapshot{
		expiresAt:      expiresAt,
		byName:         make(map[string]string, len(agents)),
		byRoleKey:      make(map[string]string, len(agents)),
		byPreviousName: make(map[string]string, len(agents)),
		byLowerName:    make(map[string]string, len(agents)),
		byLowerRoleKey: make(map[string]string, len(agents)),
		byLowerPrev:    make(map[string]string, len(agents)),
		idToName:       make(map[string]string, len(agents)),
	}
	for _, ag := range agents {
		if ag.Archived || strings.TrimSpace(ag.ID) == "" {
			continue
		}
		id := strings.TrimSpace(ag.ID)
		if name := strings.TrimSpace(ag.Name); name != "" {
			if _, exists := snap.byName[name]; !exists {
				snap.byName[name] = id
			}
			low := strings.ToLower(name)
			if _, exists := snap.byLowerName[low]; !exists {
				snap.byLowerName[low] = id
			}
			if _, exists := snap.idToName[id]; !exists {
				snap.idToName[id] = name
			}
		}
		if rk := strings.TrimSpace(ag.RoleKey); rk != "" {
			if _, exists := snap.byRoleKey[rk]; !exists {
				snap.byRoleKey[rk] = id
			}
			low := strings.ToLower(rk)
			if _, exists := snap.byLowerRoleKey[low]; !exists {
				snap.byLowerRoleKey[low] = id
			}
		}
		for _, prev := range ag.PreviousNames {
			cleanPrev := strings.TrimSpace(prev)
			if cleanPrev == "" {
				continue
			}
			if _, exists := snap.byPreviousName[cleanPrev]; !exists {
				snap.byPreviousName[cleanPrev] = id
			}
			low := strings.ToLower(cleanPrev)
			if _, exists := snap.byLowerPrev[low]; !exists {
				snap.byLowerPrev[low] = id
			}
		}
	}
	return snap
}

func isArchivedEntry(item map[string]any) bool {
	if item == nil {
		return false
	}
	if b, ok := item["archived"].(bool); ok && b {
		return true
	}
	if v := strings.TrimSpace(mapString(item, "archived_at", "archivedAt")); v != "" {
		return true
	}
	return strings.EqualFold(mapString(item, "status"), "archived")
}

func extractObjectSlice(envelope map[string]any, keys ...string) []map[string]any {
	if envelope == nil {
		return nil
	}
	for _, k := range keys {
		raw, ok := envelope[k]
		if !ok || raw == nil {
			continue
		}
		arr, ok := raw.([]any)
		if !ok {
			continue
		}
		out := make([]map[string]any, 0, len(arr))
		for _, el := range arr {
			if m, ok := el.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	return nil
}

func extractStringSliceField(m map[string]any, keys ...string) []string {
	if m == nil {
		return nil
	}
	var out []string
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case []string:
			for _, s := range v {
				if clean := strings.TrimSpace(s); clean != "" {
					out = append(out, clean)
				}
			}
		case []any:
			for _, el := range v {
				if s, ok := el.(string); ok {
					if clean := strings.TrimSpace(s); clean != "" {
						out = append(out, clean)
					}
				}
			}
		case string:
			for _, part := range strings.Split(v, ",") {
				if clean := strings.TrimSpace(part); clean != "" {
					out = append(out, clean)
				}
			}
		}
	}
	return out
}

func mapString(m map[string]any, keys ...string) string {
	if m == nil {
		return ""
	}
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		if s, ok := v.(string); ok {
			if clean := strings.TrimSpace(s); clean != "" {
				return clean
			}
		}
	}
	return ""
}

type projectSnapshot struct {
	expiresAt  time.Time
	byKey      map[string]string
	byLowerKey map[string]string
}

type projectDirectory struct {
	mu    sync.Mutex
	ttl   time.Duration
	nowFn func() time.Time
	cache *projectSnapshot
}

func newProjectDirectory(ttl time.Duration) *projectDirectory {
	if ttl <= 0 {
		ttl = defaultDirectoryTTL
	}
	return &projectDirectory{
		ttl:   ttl,
		nowFn: time.Now,
	}
}

func (d *projectDirectory) setTTL(ttl time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if ttl <= 0 {
		ttl = defaultDirectoryTTL
	}
	d.ttl = ttl
	d.cache = nil
}

func (d *projectDirectory) now() time.Time {
	d.mu.Lock()
	fn := d.nowFn
	d.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

func (d *projectDirectory) currentTTL() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ttl <= 0 {
		return defaultDirectoryTTL
	}
	return d.ttl
}

func (d *projectDirectory) lookupCached(ref string) (string, bool) {
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cache == nil || !now.Before(d.cache.expiresAt) {
		return "", false
	}
	return d.cache.match(ref)
}

func (d *projectDirectory) storeSnapshot(snap *projectSnapshot) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cache = snap
}

func (s *projectSnapshot) match(ref string) (string, bool) {
	if s == nil {
		return "", false
	}
	if id := s.byKey[ref]; id != "" {
		return id, true
	}
	if id := s.byLowerKey[strings.ToLower(ref)]; id != "" {
		return id, true
	}
	return "", false
}

func (e *Executor) ensureProjectDirectory() *projectDirectory {
	e.projDirOnce.Do(func() {
		if e.projDir == nil {
			e.projDir = newProjectDirectory(defaultDirectoryTTL)
		}
	})
	return e.projDir
}

// ResolveProjectID resolves a Multica project reference (UUID, display name, slug, or identifier)
// to a canonical Project ID using a TTL-cached `multica project list --output json` snapshot.
// Resolution failures return a deterministic pre-write rejection (errcode.ErrEffectRejected).
func (e *Executor) ResolveProjectID(ctx context.Context, ref string) (string, error) {
	clean := strings.TrimSpace(ref)
	if clean == "" {
		return "", nil
	}
	if uuidPattern.MatchString(clean) {
		return strings.ToLower(clean), nil
	}

	pdir := e.ensureProjectDirectory()
	if id, ok := pdir.lookupCached(clean); ok {
		return id, nil
	}

	args := e.appendScopeFlags([]string{cmdProject, "list"})
	args = append(args, flagOutput, outputJSON)
	stdout, stderr, err := e.runCLI(ctx, args)
	if err != nil {
		detail := cliErrorDetail(stdout, stderr, err)
		return "", preWriteRejectErr(
			fmt.Sprintf("multica project directory lookup failed before write: %s", detail),
			"verify multica CLI connectivity and workspace_id/profile before retrying",
			err,
		)
	}

	projects, parseErr := parseProjectListJSON(stdout)
	if parseErr != nil {
		return "", preWriteRejectErr(
			fmt.Sprintf("failed parsing multica project directory JSON: %s", parseErr.Error()),
			"verify multica project list --output json returns valid JSON",
			parseErr,
		)
	}

	snap := buildProjectSnapshot(projects, pdir.now().Add(pdir.currentTTL()))
	pdir.storeSnapshot(snap)

	if id, ok := snap.match(clean); ok {
		return id, nil
	}
	return "", preWriteRejectErr(
		fmt.Sprintf("multica project %q not found in workspace directory", clean),
		"check project name, slug, or UUID via 'multica project list --output json'",
		nil,
	)
}

type directoryProject struct {
	ID         string
	Name       string
	Slug       string
	Identifier string
	Archived   bool
}

func parseProjectListJSON(raw string) ([]directoryProject, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var items []map[string]any
	if strings.HasPrefix(trimmed, "[") {
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			return nil, err
		}
	} else {
		var envelope map[string]any
		if err := json.Unmarshal([]byte(trimmed), &envelope); err != nil {
			return nil, err
		}
		items = extractObjectSlice(envelope, "projects", "items", "data")
	}

	out := make([]directoryProject, 0, len(items))
	for _, item := range items {
		if item == nil {
			continue
		}
		id := mapString(item, "id", "project_id")
		if id == "" {
			continue
		}
		out = append(out, directoryProject{
			ID:         id,
			Name:       mapString(item, "name", "title"),
			Slug:       mapString(item, "slug", "key"),
			Identifier: mapString(item, "identifier"),
			Archived:   isArchivedEntry(item),
		})
	}
	return out, nil
}

func buildProjectSnapshot(projects []directoryProject, expiresAt time.Time) *projectSnapshot {
	snap := &projectSnapshot{
		expiresAt:  expiresAt,
		byKey:      make(map[string]string, len(projects)*4),
		byLowerKey: make(map[string]string, len(projects)*4),
	}
	for _, p := range projects {
		if p.Archived || strings.TrimSpace(p.ID) == "" {
			continue
		}
		id := strings.TrimSpace(p.ID)
		for _, alias := range []string{id, p.Name, p.Slug, p.Identifier} {
			clean := strings.TrimSpace(alias)
			if clean == "" {
				continue
			}
			if _, exists := snap.byKey[clean]; !exists {
				snap.byKey[clean] = id
			}
			low := strings.ToLower(clean)
			if _, exists := snap.byLowerKey[low]; !exists {
				snap.byLowerKey[low] = id
			}
		}
	}
	return snap
}
