package pi

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/adapters/executil"
	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	callerHMACKeyFile = ".caller-hmac-key"
	callerTokenPrefix = "xtc1."
	callerTokenDomain = "caller-v1:"
	defaultTokenTTL   = time.Hour
)

type preparedSession struct {
	resumeID          string
	sessionDir        string
	migratedLegacyKey string
	rotatedFromID     string
}

func resolveInstructionsHash(ctx context.Context, req sdk.DispatchRequest) string {
	if strings.TrimSpace(req.SystemPrompt) != "" {
		return sdk.ComputeInstructionsHash(req.SystemPrompt)
	}
	if req.Metadata != nil {
		if h := strings.TrimSpace(req.Metadata[sdk.MetaKeyInstructionsHash]); h != "" {
			return h
		}
	}
	if h := sdk.InstructionsHashFromContext(ctx); h != "" {
		return h
	}
	return sdk.ComputeInstructionsHash("")
}

func shortHash(h string) string {
	if len(h) <= 12 {
		return h
	}
	return h[:12]
}

func (e *Executor) recordSessionRotation(ctx context.Context, sessionKey, agentName, requestID, oldSessionID, oldHash, newHash string) {
	logger.Info(ctx, "invalidating stale pi session after instructions hash change",
		zap.String("session_key", sessionKey),
		zap.String("agent", agentName),
		zap.String("old_session_id", oldSessionID),
		zap.String("old_instructions_hash", shortHash(oldHash)),
		zap.String("new_instructions_hash", shortHash(newHash)),
	)
	if as, ok := e.sessions.(store.AuditStore); ok && !store.IsNil(as) {
		reqID := executil.FirstNonEmpty(logger.RequestIDFromContext(ctx), requestID)
		if err := as.RecordAudit(ctx, store.AuditEntry{
			RequestID: reqID,
			Actor:     executil.FirstNonEmpty(agentName, "system"),
			Action:    "session.rotate",
			Target:    sessionKey,
			Status:    "rotated",
			Summary: fmt.Sprintf("rotated session_id=%s on instructions_hash change (%s -> %s)",
				oldSessionID, shortHash(oldHash), shortHash(newHash)),
		}); err != nil {
			logger.Warn(ctx, "failed recording session rotation audit entry", zap.Error(err))
		}
	}
}

func (e *Executor) prepareSession(ctx context.Context, sessionKey, legacyKey, agentName, cwd, instructionsHash, requestID string) (preparedSession, error) {
	if sessionKey == "" {
		return preparedSession{}, nil
	}
	baseDir := strings.TrimSpace(e.cfg.SessionDir)
	if baseDir == "" {
		baseDir = filepath.Join(e.workspaceRoot, "data", "pi-sessions")
	}
	sessionDir := filepath.Join(baseDir, sanitizeDirSegment(agentName))
	if mkErr := os.MkdirAll(sessionDir, 0o750); mkErr != nil {
		return preparedSession{}, errcode.ErrInternal.WithMsg("failed creating pi session directory").Wrap(mkErr)
	}
	if e.sessions == nil {
		return preparedSession{sessionDir: sessionDir}, nil
	}
	lookupKey := sessionKey
	existing, found, getErr := e.sessions.GetSession(ctx, sessionKey)
	if getErr != nil {
		return preparedSession{}, getErr
	}
	if !found && legacyKey != "" && legacyKey != sessionKey {
		existing, found, getErr = e.sessions.GetSession(ctx, legacyKey)
		if getErr != nil {
			return preparedSession{}, getErr
		}
		if found {
			lookupKey = legacyKey
		}
	}
	if !found {
		return preparedSession{sessionDir: sessionDir}, nil
	}
	ttl := e.cfg.SessionTTLDuration()
	expired := false
	if ts, parseErr := time.Parse(time.RFC3339, existing.UpdatedAt); parseErr == nil {
		if ttl > 0 && time.Since(ts) > ttl {
			expired = true
		}
	}
	cwdChanged := !sessionMatchesRepo(ctx, existing.CWD, cwd)
	instructionsChanged := existing.InstructionsHash != "" && instructionsHash != "" && existing.InstructionsHash != instructionsHash
	if expired || cwdChanged || instructionsChanged {
		_ = e.sessions.DeleteSession(ctx, lookupKey)
		var rotatedFromID string
		if !expired && !cwdChanged && instructionsChanged {
			rotatedFromID = existing.SessionID
			e.recordSessionRotation(ctx, lookupKey, agentName, requestID, existing.SessionID, existing.InstructionsHash, instructionsHash)
		}
		return preparedSession{
			sessionDir:    sessionDir,
			rotatedFromID: rotatedFromID,
		}, nil
	}
	var migratedLegacyKey string
	if lookupKey != sessionKey {
		migratedLegacyKey = lookupKey
	}
	return preparedSession{
		resumeID:          existing.SessionID,
		sessionDir:        sessionDir,
		migratedLegacyKey: migratedLegacyKey,
	}, nil
}

func resolveMainCheckout(ctx context.Context, cwd string, meta map[string]string) string {
	if meta != nil {
		if mc := strings.TrimSpace(meta[sdk.MetaKeyMainCheckout]); mc != "" {
			if strings.TrimSpace(meta[sdk.MetaKeyRemoteNode]) != "" {
				return mc
			}
			if resolved := gitutil.ResolveMainCheckout(ctx, mc); resolved != "" {
				return resolved
			}
			return mc
		}
	}
	return gitutil.ResolveMainCheckout(ctx, cwd)
}

func sessionMatchesRepo(ctx context.Context, existingCWD, currentRepo string) bool {
	prev := strings.TrimSpace(existingCWD)
	curr := strings.TrimSpace(currentRepo)
	if prev == "" || curr == "" {
		return true
	}
	if prev == curr {
		return true
	}
	resolvedPrev := gitutil.ResolveMainCheckout(ctx, prev)
	return resolvedPrev != "" && resolvedPrev == curr
}

func (e *Executor) resolveCWD(reqCWD string) string {
	if s := strings.TrimSpace(reqCWD); s != "" {
		return s
	}
	if s := strings.TrimSpace(e.cfg.CWD); s != "" {
		return s
	}
	if s := strings.TrimSpace(e.workspaceRoot); s != "" {
		return s
	}
	if wd, err := os.Getwd(); err == nil {
		return wd
	}
	return "."
}

func (e *Executor) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := e.cfg.TimeoutDuration()
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= timeout {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

func (e *Executor) ensureBoundTask(ctx context.Context, req sdk.DispatchRequest) (string, sdk.DispatchRequest, error) {
	taskID := ""
	if req.Metadata != nil {
		taskID = strings.TrimSpace(req.Metadata[sdk.MetaKeyTaskID])
	}
	if taskID == "" && e.sessions != nil {
		if ts, ok := e.sessions.(store.TaskStore); ok && !store.IsNil(ts) {
			title := deriveTaskTitle(req)
			created, err := ts.CreateTask(
				ctx,
				title,
				executil.FirstNonEmpty(req.AgentName, defaultSegment),
				store.TaskStatusInProgress,
				executil.FirstNonEmpty(req.Channel, "cli"),
				"",
				strings.TrimSpace(req.RequestID),
			)
			if err != nil {
				return "", req, err
			}
			taskID = created.ID
			cloned := make(map[string]string, len(req.Metadata)+1)
			for k, v := range req.Metadata {
				cloned[k] = v
			}
			cloned[sdk.MetaKeyTaskID] = taskID
			req.Metadata = cloned
		}
	}
	return taskID, req, nil
}

func deriveTaskTitle(req sdk.DispatchRequest) string {
	raw := executil.FirstNonEmpty(req.UntrustedContent, req.RenderedPrompt)
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "```") {
			continue
		}
		runes := []rune(trimmed)
		if len(runes) > 96 {
			return string(runes[:96])
		}
		return trimmed
	}
	return "Agent dispatch: " + executil.FirstNonEmpty(req.AgentName, defaultSegment)
}

func (e *Executor) mintCallerToken(agentName, taskID string) (string, error) {
	e.mu.Lock()
	minter := e.callerTokenMinter
	e.mu.Unlock()
	if minter != nil {
		return minter(agentName, taskID)
	}
	return defaultMintCallerToken(e.resolveHMACDataDir(), agentName, taskID)
}

func (e *Executor) resolveHMACDataDir() string {
	if ws := strings.TrimSpace(e.workspaceRoot); ws != "" {
		return filepath.Join(ws, "data")
	}
	if sd := strings.TrimSpace(e.cfg.SessionDir); sd != "" {
		return filepath.Dir(sd)
	}
	return ""
}

type callerTokenClaims struct {
	AgentName string `json:"agent"`
	TaskID    string `json:"task_id,omitempty"`
	IssuedAt  int64  `json:"iat"`
	ExpiresAt int64  `json:"exp"`
	Nonce     string `json:"nonce"`
}

var (
	piFallbackHMACOnce sync.Once
	piFallbackHMACKey  []byte
	piHMACFileMu       sync.Mutex
)

func defaultMintCallerToken(dataDir, agentName, taskID string) (string, error) {
	key, err := resolvePiCallerHMACKey(dataDir)
	if err != nil {
		return "", err
	}
	var nonceBuf [8]byte
	if _, err := rand.Read(nonceBuf[:]); err != nil {
		return "", err
	}
	now := time.Now().UTC()
	rawJSON, err := json.Marshal(callerTokenClaims{
		AgentName: strings.TrimSpace(agentName),
		TaskID:    strings.TrimSpace(taskID),
		IssuedAt:  now.Unix(),
		ExpiresAt: now.Add(defaultTokenTTL).Unix(),
		Nonce:     hex.EncodeToString(nonceBuf[:]),
	})
	if err != nil {
		return "", err
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(rawJSON)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(callerTokenDomain + payloadB64))
	sigB64 := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return callerTokenPrefix + payloadB64 + "." + sigB64, nil
}

func resolvePiCallerHMACKey(dataDir string) ([]byte, error) {
	trimmed := strings.TrimSpace(dataDir)
	if trimmed == "" {
		var genErr error
		piFallbackHMACOnce.Do(func() {
			buf := make([]byte, 32)
			if _, err := rand.Read(buf); err != nil {
				genErr = err
				return
			}
			piFallbackHMACKey = buf
		})
		if genErr != nil {
			return nil, genErr
		}
		return piFallbackHMACKey, nil
	}

	piHMACFileMu.Lock()
	defer piHMACFileMu.Unlock()

	if err := os.MkdirAll(trimmed, 0o750); err != nil {
		return nil, err
	}
	keyPath := filepath.Join(trimmed, callerHMACKeyFile)
	if raw, ok := readPiHMACKeyFile(keyPath); ok {
		return raw, nil
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- workspace dataDir key path
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			if raw, ok := readPiHMACKeyFile(keyPath); ok {
				return raw, nil
			}
		}
		return nil, err
	}
	_, wErr := f.Write(buf)
	cErr := f.Close()
	if wErr != nil {
		return nil, wErr
	}
	if cErr != nil {
		return nil, cErr
	}
	return buf, nil
}

func readPiHMACKeyFile(targetPath string) ([]byte, bool) {
	lstatInfo, err := os.Lstat(targetPath)
	if err != nil || lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return nil, false
	}
	f, err := os.Open(targetPath) // #nosec G304 -- Lstat-verified regular file in workspace dataDir
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	fstatInfo, err := f.Stat()
	if err != nil || !fstatInfo.Mode().IsRegular() || !os.SameFile(lstatInfo, fstatInfo) {
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, 64))
	if err != nil || len(raw) != 32 {
		return nil, false
	}
	return raw, true
}

// BuildSessionKey derives a deterministic Pi/OMP session key from req.
// Direct threads share continuous session key `pi:<channel>:<threadID>:<agentName>`, while
// group chats isolate unrelated conversations via `pi:<channel>:<threadID>:topic:<topicRoot>:<agentName>`.
func BuildSessionKey(req sdk.DispatchRequest) string {
	th := strings.TrimSpace(req.ThreadID)
	if th == "" {
		return ""
	}
	ch := executil.FirstNonEmpty(req.Channel, defaultSegment)
	ag := executil.FirstNonEmpty(req.AgentName, defaultSegment)
	if strings.EqualFold(strings.TrimSpace(req.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeGroup) {
		topicRoot := executil.FirstNonEmpty(
			req.Metadata[sdk.MetaKeyRootMessageID],
			req.Metadata[sdk.MetaKeyReplyTo],
			req.Metadata[sdk.MetaKeyMessageID],
			req.RequestID,
		)
		if topicRoot != "" {
			return "pi:" + ch + ":" + th + ":topic:" + topicRoot + ":" + ag
		}
	}
	return "pi:" + ch + ":" + th + ":" + ag
}

func buildLegacySessionKey(channel, threadID, agentName string) string {
	th := strings.TrimSpace(threadID)
	if th == "" {
		return ""
	}
	ch := executil.FirstNonEmpty(channel, defaultSegment)
	ag := executil.FirstNonEmpty(agentName, defaultSegment)
	return ch + ":" + th + ":" + ag
}

func sanitizeDirSegment(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return defaultSegment
	}
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return defaultSegment
	}
	return out
}
