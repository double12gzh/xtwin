package node

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

// ServeStdio runs a pure-Go NDJSON-RPC 2.0 server loop over in and out strictly confined to configured roots.
func ServeStdio(ctx context.Context, in io.Reader, out io.Writer, opts ServerOptions) error {
	srv, err := buildServer(ctx, "stdio", opts)
	if err != nil {
		return err
	}
	defer srv.tasks.CloseAndWait()

	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), maxRPCLineBytes)
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)

	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req rpcRequest
		if jErr := json.Unmarshal([]byte(line), &req); jErr != nil {
			_ = enc.Encode(rpcResponse{
				JSONRPC: "2.0",
				Error:   &rpcError{Code: rpcErrParse, Message: "parse error"},
			})
			continue
		}
		resp := srv.dispatch(ctx, req)
		if wErr := enc.Encode(resp); wErr != nil {
			return wErr
		}
	}
	return scanner.Err()
}

func buildServer(ctx context.Context, transport string, opts ServerOptions) (*stdioServer, error) {
	srv, err := buildStdioServer(opts)
	if err != nil {
		return nil, err
	}
	srv.transport = transport
	srv.tasks = newTaskManager(ctx, opts)
	return srv, nil
}

func buildStdioServer(opts ServerOptions) (*stdioServer, error) {
	hasDual := hasNonEmptyEntries(opts.AllowedRepoRoots) || hasNonEmptyEntries(opts.AllowedWorktreeRoots)
	rawLegacy := strings.TrimSpace(opts.AllowedRoot)

	if !hasDual {
		if rawLegacy == "" {
			return nil, errcode.ErrParamMissing.WithMsg("--allowed-root is required for xtwin node --stdio")
		}
		evalRoot, err := resolveRootPath(rawLegacy, false, "--allowed-root")
		if err != nil {
			return nil, err
		}
		return &stdioServer{
			allowedRoot:   evalRoot,
			repoRoots:     []string{evalRoot},
			worktreeRoots: []string{evalRoot},
			combinedRoots: []string{evalRoot},
			readonly:      opts.Readonly,
		}, nil
	}

	var err error
	repoRoots, err := resolveRootList(opts.AllowedRepoRoots, false, "--allowed-repo-roots")
	if err != nil {
		return nil, err
	}
	worktreeRoots, err := resolveRootList(opts.AllowedWorktreeRoots, true, "--allowed-worktree-roots")
	if err != nil {
		return nil, err
	}

	var legacyEval string
	if rawLegacy != "" {
		legacyEval, err = resolveRootPath(rawLegacy, false, "--allowed-root")
		if err != nil {
			return nil, err
		}
		if len(repoRoots) == 0 {
			repoRoots = []string{legacyEval}
		}
	}

	combined := mergeUniqueStrings(repoRoots, worktreeRoots)
	if len(combined) == 0 {
		return nil, errcode.ErrParamMissing.WithMsg("at least one valid root is required for xtwin node --stdio")
	}

	return &stdioServer{
		allowedRoot:   legacyEval,
		repoRoots:     repoRoots,
		worktreeRoots: worktreeRoots,
		combinedRoots: combined,
		readonly:      opts.Readonly,
	}, nil
}

func hasNonEmptyEntries(items []string) bool {
	for _, s := range items {
		if strings.TrimSpace(s) != "" {
			return true
		}
	}
	return false
}

func resolveRootList(raws []string, allowMissing bool, flagName string) ([]string, error) {
	if len(raws) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(raws))
	out := make([]string, 0, len(raws))
	for _, raw := range raws {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		resolved, err := resolveRootPath(raw, allowMissing, flagName)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[resolved]; dup {
			continue
		}
		seen[resolved] = struct{}{}
		out = append(out, resolved)
	}
	return out, nil
}

func resolveRootPath(raw string, allowMissing bool, flagName string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, "\x00\r\n") {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid %s path %q", flagName, raw))
	}
	absRoot, err := filepath.Abs(trimmed)
	if err != nil {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid %s path", flagName)).Wrap(err)
	}
	cleanAbs := filepath.Clean(absRoot)
	if isFilesystemRoot(cleanAbs) {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("%s '/' is forbidden", flagName))
	}
	if !allowMissing {
		evalRoot, evalErr := filepath.EvalSymlinks(cleanAbs)
		if evalErr != nil {
			return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("failed resolving %s %q: %v", flagName, cleanAbs, evalErr)).Wrap(evalErr)
		}
		cleanEval := filepath.Clean(evalRoot)
		if isFilesystemRoot(cleanEval) {
			return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("%s '/' is forbidden", flagName))
		}
		info, statErr := os.Stat(cleanEval)
		if statErr != nil || !info.IsDir() {
			return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("%s must be an existing directory", flagName))
		}
		return cleanEval, nil
	}

	evalRoot, err := evalPathAllowMissing(cleanAbs)
	if err != nil {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("failed resolving %s %q: %v", flagName, cleanAbs, err)).Wrap(err)
	}
	if isFilesystemRoot(evalRoot) {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("%s '/' is forbidden", flagName))
	}
	if info, statErr := os.Stat(evalRoot); statErr == nil && !info.IsDir() {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("%s must be a directory", flagName))
	}
	return evalRoot, nil
}

func isFilesystemRoot(p string) bool {
	clean := filepath.Clean(p)
	vol := filepath.VolumeName(clean)
	return clean == string(filepath.Separator) || clean == vol+string(filepath.Separator)
}

func evalPathAllowMissing(cleanAbs string) (string, error) {
	if _, err := os.Lstat(cleanAbs); err == nil {
		eval, evalErr := filepath.EvalSymlinks(cleanAbs)
		if evalErr != nil {
			return "", evalErr
		}
		return filepath.Clean(eval), nil
	}
	cur := cleanAbs
	var tail []string
	for !isFilesystemRoot(cur) {
		if _, err := os.Lstat(cur); err == nil {
			break
		}
		tail = append(tail, filepath.Base(cur))
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	baseEval, err := filepath.EvalSymlinks(cur)
	if err != nil {
		return "", err
	}
	info, statErr := os.Stat(baseEval)
	if statErr != nil || !info.IsDir() {
		return "", fmt.Errorf("ancestor %q is not a directory", baseEval)
	}
	res := filepath.Clean(baseEval)
	for i := len(tail) - 1; i >= 0; i-- {
		res = filepath.Join(res, tail[i])
	}
	return filepath.Clean(res), nil
}

func mergeUniqueStrings(groups ...[]string) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, grp := range groups {
		for _, item := range grp {
			if item == "" {
				continue
			}
			if _, ok := seen[item]; ok {
				continue
			}
			seen[item] = struct{}{}
			out = append(out, item)
		}
	}
	return out
}

type stdioServer struct {
	transport     string
	allowedRoot   string
	repoRoots     []string
	worktreeRoots []string
	combinedRoots []string
	readonly      bool
	tasks         *taskManager
}

func (s *stdioServer) dispatch(ctx context.Context, req rpcRequest) rpcResponse {
	var (
		res any
		err error
	)
	switch req.Method {
	case MethodPing:
		res = PingResult{
			OK:                   true,
			Transport:            s.transport,
			AllowedRoot:          s.allowedRoot,
			AllowedRepoRoots:     slicesClone(s.repoRoots),
			AllowedWorktreeRoots: slicesClone(s.worktreeRoots),
			Readonly:             s.readonly,
		}
	case MethodFSRead:
		res, err = s.handleFSRead(req.Params)
	case MethodFSList:
		res, err = s.handleFSList(req.Params)
	case MethodGitStatus:
		res, err = s.handleGitStatus(ctx, req.Params)
	case MethodGitDiff:
		res, err = s.handleGitDiff(ctx, req.Params)
	case MethodGitLog:
		res, err = s.handleGitLog(ctx, req.Params)
	case MethodGitFetch:
		res, err = s.handleGitFetch(ctx, req.Params)
	case MethodGitSwitchOrWorktree, methodGitSwitchLower:
		res, err = s.handleGitSwitchOrWorktree(ctx, req.Params)
	case MethodGitWorktreeAdd:
		res, err = s.handleGitWorktreeAdd(ctx, req.Params)
	case MethodGitWorktreeCleanup:
		res, err = s.handleGitWorktreeCleanup(ctx, req.Params)
	case MethodGitCheckCommits:
		res, err = s.handleGitCheckCommits(ctx, req.Params)
	case MethodGitPush:
		res, err = s.handleGitPush(ctx, req.Params)
	case MethodRepoInventory:
		res, err = s.handleRepoInventory(ctx, req.Params)
	case MethodTaskStart:
		res, err = s.handleTaskStart(req.Params) //nolint:contextcheck // detached task binds to server lifetime context so client disconnect does not kill subprocess
	case MethodTaskAttach:
		res, err = s.handleTaskAttach(ctx, req.Params)
	case MethodTaskStatus:
		res, err = s.handleTaskStatus(req.Params)
	case MethodTaskCancel:
		res, err = s.handleTaskCancel(req.Params)
	default:
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: rpcErrMethodNotFound, Message: fmt.Sprintf("unknown method %q", req.Method), Category: catParamInvalid},
		}
	}
	if err != nil {
		category := ""
		var ec *errcode.ErrCode
		if errors.As(err, &ec) && ec != nil {
			category = ec.Category
		}
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: rpcErrApp, Message: logger.RedactSecrets(err.Error()), Category: category},
		}
	}
	raw, mErr := json.Marshal(res)
	if mErr != nil {
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: rpcErrInternal, Message: "failed encoding response"},
		}
	}
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      req.ID,
		Result:  raw,
	}
}

func slicesClone(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	cp := make([]string, len(in))
	copy(cp, in)
	return cp
}

func hasDotDotSegment(p string) bool {
	cleaned := strings.ReplaceAll(p, "\\", "/")
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func findContainingRoot(roots []string, target string) (string, bool) {
	cleanTarget := filepath.Clean(target)
	for _, root := range roots {
		if isWithinRoot(root, cleanTarget) {
			return root, true
		}
	}
	return "", false
}

func (s *stdioServer) resolveConfinedExisting(relOrSub string, roots []string) (string, string, error) {
	if len(roots) == 0 {
		return "", "", errcode.ErrSecurityHighRisk.WithMsg("no allowed roots configured").Wrap(errcode.ErrEffectRejected)
	}
	p := strings.TrimSpace(relOrSub)
	if strings.ContainsAny(p, "\x00\r\n") {
		return "", "", errcode.ErrParamInvalid.WithMsg("invalid path characters")
	}
	if hasDotDotSegment(p) {
		return "", "", errcode.ErrSecurityHighRisk.WithMsg("path traversal '..' escapes allowed roots").Wrap(errcode.ErrEffectRejected)
	}
	if p == "" || p == "." {
		return roots[0], roots[0], nil
	}
	if filepath.IsAbs(p) {
		clean := filepath.Clean(p)
		lfi, lErr := os.Lstat(clean)
		if lErr != nil {
			// Check whether the non-existent absolute path would even be inside roots.
			eval, evalErr := evalPathAllowMissing(clean)
			if evalErr != nil {
				return "", "", lErr
			}
			if _, ok := findContainingRoot(roots, eval); !ok {
				return "", "", errcode.ErrSecurityHighRisk.WithMsg("path escapes allowed roots").Wrap(errcode.ErrEffectRejected)
			}
			return "", "", lErr
		}
		if lfi.Mode()&os.ModeSymlink != 0 {
			evalTarget, evalErr := filepath.EvalSymlinks(clean)
			if evalErr != nil {
				return "", "", errcode.ErrSecurityHighRisk.WithMsg("symlink escapes allowed roots").Wrap(errcode.ErrEffectRejected)
			}
			cleanEval := filepath.Clean(evalTarget)
			root, ok := findContainingRoot(roots, cleanEval)
			if !ok {
				return "", "", errcode.ErrSecurityHighRisk.WithMsg("symlink escapes allowed roots").Wrap(errcode.ErrEffectRejected)
			}
			return cleanEval, root, nil
		}
		evalTarget, evalErr := filepath.EvalSymlinks(clean)
		if evalErr != nil {
			return "", "", evalErr
		}
		cleanEval := filepath.Clean(evalTarget)
		root, ok := findContainingRoot(roots, cleanEval)
		if !ok {
			return "", "", errcode.ErrSecurityHighRisk.WithMsg("resolved path escapes allowed roots").Wrap(errcode.ErrEffectRejected)
		}
		return cleanEval, root, nil
	}

	var lastNotExist error
	for _, root := range roots {
		candidate := filepath.Clean(filepath.Join(root, p))
		if !isWithinRoot(root, candidate) {
			return "", "", errcode.ErrSecurityHighRisk.WithMsg("path escapes allowed roots").Wrap(errcode.ErrEffectRejected)
		}
		lfi, lErr := os.Lstat(candidate)
		if lErr != nil {
			if os.IsNotExist(lErr) {
				lastNotExist = lErr
				continue
			}
			return "", "", lErr
		}
		if lfi.Mode()&os.ModeSymlink != 0 {
			evalTarget, evalErr := filepath.EvalSymlinks(candidate)
			if evalErr != nil || !isWithinRoot(root, filepath.Clean(evalTarget)) {
				return "", "", errcode.ErrSecurityHighRisk.WithMsg("symlink escapes allowed roots").Wrap(errcode.ErrEffectRejected)
			}
			return filepath.Clean(evalTarget), root, nil
		}
		evalTarget, evalErr := filepath.EvalSymlinks(candidate)
		if evalErr != nil {
			return "", "", evalErr
		}
		cleanEval := filepath.Clean(evalTarget)
		if !isWithinRoot(root, cleanEval) {
			return "", "", errcode.ErrSecurityHighRisk.WithMsg("resolved path escapes allowed roots").Wrap(errcode.ErrEffectRejected)
		}
		return cleanEval, root, nil
	}
	if lastNotExist != nil {
		return "", "", lastNotExist
	}
	return "", "", os.ErrNotExist
}

func (s *stdioServer) resolveConfinedWorktreeTarget(relOrSub string, allowMissing, rejectSymlinkLeaf, createParent bool) (string, string, error) {
	if len(s.worktreeRoots) == 0 {
		return "", "", errcode.ErrSecurityHighRisk.WithMsg("no writable allowed-worktree-roots configured").Wrap(errcode.ErrEffectRejected)
	}
	p := strings.TrimSpace(relOrSub)
	if p == "" || p == "." {
		return "", "", errcode.ErrParamInvalid.WithMsg("worktree target path is required")
	}
	if strings.ContainsAny(p, "\x00\r\n") {
		return "", "", errcode.ErrParamInvalid.WithMsg("invalid target path characters")
	}
	if hasDotDotSegment(p) {
		return "", "", errcode.ErrSecurityHighRisk.WithMsg("target path traversal '..' escapes allowed-worktree-roots").Wrap(errcode.ErrEffectRejected)
	}

	var candidate string
	if filepath.IsAbs(p) {
		candidate = filepath.Clean(p)
	} else {
		candidate = filepath.Clean(filepath.Join(s.worktreeRoots[0], p))
		if !isWithinRoot(s.worktreeRoots[0], candidate) || candidate == s.worktreeRoots[0] {
			return "", "", errcode.ErrSecurityHighRisk.WithMsg("target path escapes allowed-worktree-roots").Wrap(errcode.ErrEffectRejected)
		}
	}

	if rejectSymlinkLeaf {
		if lfi, lErr := os.Lstat(candidate); lErr == nil && lfi.Mode()&os.ModeSymlink != 0 {
			return "", "", errcode.ErrSecurityHighRisk.WithMsg("symlink leaf rejected inside allowed-worktree-roots").Wrap(errcode.ErrEffectRejected)
		}
	}

	var evalTarget string
	var err error
	if allowMissing {
		evalTarget, err = evalPathAllowMissing(candidate)
	} else {
		evalTarget, err = filepath.EvalSymlinks(candidate)
	}
	if err != nil {
		if !allowMissing && os.IsNotExist(err) {
			return "", "", err
		}
		return "", "", errcode.ErrSecurityHighRisk.WithMsg("failed resolving target path inside allowed-worktree-roots").Wrap(errcode.ErrEffectRejected)
	}
	evalTarget = filepath.Clean(evalTarget)
	root, ok := findContainingRoot(s.worktreeRoots, evalTarget)
	if !ok || evalTarget == root {
		return "", "", errcode.ErrSecurityHighRisk.WithMsg("target path is outside allowed-worktree-roots").Wrap(errcode.ErrEffectRejected)
	}
	if createParent {
		parent := filepath.Dir(evalTarget)
		if mkErr := os.MkdirAll(parent, 0o750); mkErr != nil {
			return "", "", mkErr
		}
	}
	return evalTarget, root, nil
}

func isWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func (s *stdioServer) handleFSRead(rawParams json.RawMessage) (ReadFileResult, error) {
	var p struct {
		Path   string `json:"path"`
		Offset int64  `json:"offset"`
		Limit  int    `json:"limit"`
	}
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return ReadFileResult{}, errcode.ErrParamInvalid.Wrap(err)
		}
	}
	if strings.TrimSpace(p.Path) == "" {
		return ReadFileResult{}, errcode.ErrParamMissing.WithMsg("path is required")
	}
	if p.Offset < 0 {
		return ReadFileResult{}, errcode.ErrParamInvalid.WithMsg("offset must be >= 0")
	}
	limit := p.Limit
	if limit <= 0 {
		limit = defaultReadLimitBytes
	}
	if limit > maxReadLimitBytes {
		limit = maxReadLimitBytes
	}

	resolved, _, err := s.resolveConfinedExisting(p.Path, s.combinedRoots)
	if err != nil {
		return ReadFileResult{}, err
	}
	fi, err := os.Lstat(resolved)
	if err != nil {
		return ReadFileResult{}, err
	}
	if !fi.Mode().IsRegular() {
		return ReadFileResult{}, errcode.ErrParamInvalid.WithMsg("path must be a regular file")
	}

	f, err := os.Open(resolved) // #nosec G304 -- resolved and symlink-verified regular file inside confined roots
	if err != nil {
		return ReadFileResult{}, err
	}
	defer func() { _ = f.Close() }()

	fInfo, err := f.Stat()
	if err != nil {
		return ReadFileResult{}, err
	}
	if !fInfo.Mode().IsRegular() {
		return ReadFileResult{}, errcode.ErrParamInvalid.WithMsg("opened descriptor is not a regular file")
	}

	total := fInfo.Size()
	if p.Offset >= total {
		return ReadFileResult{
			Path:      p.Path,
			Content:   "",
			Offset:    p.Offset,
			BytesRead: 0,
			TotalSize: total,
			EOF:       true,
		}, nil
	}
	if _, seekErr := f.Seek(p.Offset, io.SeekStart); seekErr != nil {
		return ReadFileResult{}, seekErr
	}
	buf, err := io.ReadAll(io.LimitReader(f, int64(limit)))
	if err != nil {
		return ReadFileResult{}, err
	}
	return ReadFileResult{
		Path:      p.Path,
		Content:   string(buf),
		Offset:    p.Offset,
		BytesRead: len(buf),
		TotalSize: total,
		EOF:       p.Offset+int64(len(buf)) >= total,
	}, nil
}

func (s *stdioServer) handleFSList(rawParams json.RawMessage) ([]DirEntry, error) {
	var p struct {
		Path string `json:"path"`
	}
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, errcode.ErrParamInvalid.Wrap(err)
		}
	}
	resolved, _, err := s.resolveConfinedExisting(p.Path, s.combinedRoots)
	if err != nil {
		return nil, err
	}
	dirEntries, err := os.ReadDir(resolved)
	if err != nil {
		return nil, err
	}
	out := make([]DirEntry, 0, len(dirEntries))
	for _, de := range dirEntries {
		if de.Type()&os.ModeSymlink != 0 {
			continue
		}
		var sz int64
		if fi, iErr := de.Info(); iErr == nil {
			sz = fi.Size()
		}
		out = append(out, DirEntry{
			Name:  de.Name(),
			IsDir: de.IsDir(),
			Size:  sz,
		})
	}
	return out, nil
}
