package web

import (
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/discovery"
)

type peerWorkspaceView struct {
	Alias        string `json:"alias"`
	Name         string `json:"name"`
	ServiceLabel string `json:"service_label,omitempty"`
	Preset       string `json:"preset,omitempty"`
	WebAddr      string `json:"web_addr,omitempty"`
	WebURL       string `json:"web_url,omitempty"`
	Running      bool   `json:"running"`
	HealthzOK    bool   `json:"healthz_ok"`
	Current      bool   `json:"current"`
}

func (s *Server) handleHostWorkspaces(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cfg := s.currentConfig()
	if cfg == nil || !cfg.Web.EffectiveDiscoverPeers() {
		writeJSON(ctx, w, http.StatusOK, map[string]any{
			"enabled":    false,
			"count":      0,
			"workspaces": []peerWorkspaceView{},
			"conflicts":  []discovery.Conflict{},
		})
		return
	}

	var (
		rep *discovery.Report
		err error
	)
	if s.opts.DiscoverPeersFunc != nil {
		rep, err = s.opts.DiscoverPeersFunc(ctx)
	} else {
		rep, err = discovery.Discover(ctx, discovery.Options{
			ProbeWeb:   true,
			WebTimeout: 350 * time.Millisecond,
		})
	}
	if err != nil {
		writeFail(ctx, w, http.StatusInternalServerError, err)
		return
	}

	curRoot := canonicalWebPath(cfg.WorkspaceRoot)
	curLabel := strings.TrimSpace(cfg.Workspace.ServiceLabel)
	peers := make([]peerWorkspaceView, 0, len(rep.Workspaces))
	for _, ws := range rep.Workspaces {
		isCurrent := (curRoot != "" && canonicalWebPath(ws.RuntimeDir) == curRoot) ||
			(curLabel != "" && strings.EqualFold(ws.ServiceLabel, curLabel))
		peers = append(peers, peerWorkspaceView{
			Alias:        ws.Alias,
			Name:         ws.Name,
			ServiceLabel: ws.ServiceLabel,
			Preset:       ws.Preset,
			WebAddr:      ws.Web.Addr,
			WebURL:       ws.Web.URL,
			Running:      ws.Service.Running,
			HealthzOK:    ws.Web.HealthzOK,
			Current:      isCurrent,
		})
	}

	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"enabled":    true,
		"count":      len(peers),
		"workspaces": peers,
		"conflicts":  rep.Conflicts,
	})
}

func canonicalWebPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return filepath.Clean(trimmed)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(abs)
}
