package web

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/double12gzh/xtwin/internal/security"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func (s *Server) handleSecurityScan(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.opts.Config == nil {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrConfigInvalid.WithMsg("workspace config is not initialized"))
		return
	}
	var req struct {
		Path    string `json:"path"`
		WithLLM bool   `json:"with_llm"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}
	target := strings.TrimSpace(req.Path)
	if target == "" {
		target = s.opts.Config.Workspace.PluginsDir
	}
	confined, err := s.confineScanTarget(target)
	if err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}
	target = confined
	opts := security.ScanOptions{WithLLM: req.WithLLM}
	if req.WithLLM {
		envName := strings.TrimSpace(s.opts.Config.Executor.APIKeyEnv)
		if envName == "" {
			envName = "OPENAI_API_KEY"
		}
		opts.LLM = security.LLMReviewOptions{
			BaseURL: s.opts.Config.Executor.BaseURL,
			Model:   s.opts.Config.Executor.Model,
			APIKey:  strings.TrimSpace(os.Getenv(envName)),
			Timeout: s.opts.Config.Executor.TimeoutDuration(),
		}
	}
	report, err := security.Scan(ctx, target, opts)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{"report": report})
}

// confineScanTarget keeps the audit endpoint from becoming an arbitrary filesystem read
// primitive: the target must resolve inside the workspace (or plugins dir as a fallback).
func (s *Server) confineScanTarget(raw string) (string, error) {
	root := ""
	if s.opts.Config != nil {
		root = strings.TrimSpace(s.opts.Config.WorkspaceRoot)
		if root == "" {
			root = strings.TrimSpace(s.opts.Config.Workspace.PluginsDir)
		}
	}
	if root == "" {
		return "", errcode.ErrConfigInvalid.WithMsg("workspace root is not configured")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", errcode.ErrParamInvalid.Wrap(err)
	}
	resolvedRoot, evalErr := filepath.EvalSymlinks(absRoot)
	if evalErr != nil {
		return "", errcode.ErrParamInvalid.WithMsg("workspace root is not accessible").Wrap(evalErr)
	}
	target := raw
	if !filepath.IsAbs(target) {
		target = filepath.Join(absRoot, target)
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", errcode.ErrParamInvalid.Wrap(err)
	}
	if _, statErr := os.Lstat(absTarget); statErr != nil {
		return "", errcode.ErrParamInvalid.WithMsg("security scan target is not accessible").Wrap(statErr)
	}
	resolvedTarget, evalErr := filepath.EvalSymlinks(absTarget)
	if evalErr != nil {
		return "", errcode.ErrParamInvalid.WithMsg("security scan target is not accessible").Wrap(evalErr)
	}
	rel, relErr := filepath.Rel(resolvedRoot, resolvedTarget)
	if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errcode.ErrParamInvalid.WithMsg("security scan path must stay inside the workspace")
	}
	return resolvedTarget, nil
}
