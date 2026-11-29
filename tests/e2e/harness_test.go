//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

var e2eBinPath string

func TestMain(m *testing.M) {
	var tmpBinDir string
	if preset := strings.TrimSpace(os.Getenv("XTWIN_E2E_BIN")); preset != "" {
		abs, err := filepath.Abs(preset)
		if err != nil {
			fmt.Fprintf(os.Stderr, "e2e harness: resolve XTWIN_E2E_BIN %q: %v\n", preset, err)
			os.Exit(2)
		}
		if info, err := os.Stat(abs); err != nil || info.IsDir() {
			fmt.Fprintf(os.Stderr, "e2e harness: XTWIN_E2E_BIN %q is not a valid binary\n", abs)
			os.Exit(2)
		}
		e2eBinPath = abs
	} else {
		repoRoot, err := findRepoRoot()
		if err != nil {
			fmt.Fprintf(os.Stderr, "e2e harness: locate repo root: %v\n", err)
			os.Exit(2)
		}
		tmpBinDir, err = os.MkdirTemp("", "xtwin-e2e-bin-*")
		if err != nil {
			fmt.Fprintf(os.Stderr, "e2e harness: create temp bin dir: %v\n", err)
			os.Exit(2)
		}
		binOut := filepath.Join(tmpBinDir, "xtwin")
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		cmd := exec.CommandContext(ctx, "go", "build", "-o", binOut, "./cmd/xtwin")
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		var outBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &outBuf
		buildErr := cmd.Run()
		cancel()
		if buildErr != nil {
			_ = os.RemoveAll(tmpBinDir)
			fmt.Fprintf(os.Stderr, "e2e harness: build xtwin binary failed: %v\n%s\n", buildErr, outBuf.String())
			os.Exit(2)
		}
		e2eBinPath = binOut
	}

	code := m.Run()
	if tmpBinDir != "" {
		_ = os.RemoveAll(tmpBinDir)
	}
	os.Exit(code)
}

func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("go.mod not found above working directory")
		}
		dir = parent
	}
}

type cliResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
	RawJSON  map[string]any
}

type xtwinEnv struct {
	binPath string
	wsDir   string
	env     map[string]string
}

func newXTwinEnv(t *testing.T) *xtwinEnv {
	t.Helper()
	return &xtwinEnv{
		binPath: e2eBinPath,
		wsDir:   t.TempDir(),
		env:     make(map[string]string),
	}
}

func newInitializedSoloEnv(t *testing.T) *xtwinEnv {
	t.Helper()
	e := newXTwinEnv(t)
	res := e.runCLI(t, "init", "--preset", "solo", "--dir", e.wsDir)
	assertJSONOK(t, res)
	return e
}

func (e *xtwinEnv) writeConfig(t *testing.T, yamlContent string) {
	t.Helper()
	e.writeFile(t, "config.yaml", yamlContent)
}

func (e *xtwinEnv) writeFile(t *testing.T, relPath, content string) {
	t.Helper()
	fullPath := filepath.Join(e.wsDir, relPath)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o750); err != nil {
		t.Fatalf("mkdir for %s: %v", fullPath, err)
	}
	if err := os.WriteFile(fullPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write file %s: %v", fullPath, err)
	}
}

func (e *xtwinEnv) readFile(t *testing.T, relPath string) string {
	t.Helper()
	fullPath := filepath.Join(e.wsDir, relPath)
	raw, err := os.ReadFile(fullPath)
	if err != nil {
		t.Fatalf("read file %s: %v", fullPath, err)
	}
	return string(raw)
}

func (e *xtwinEnv) runCLI(t *testing.T, args ...string) cliResult {
	t.Helper()
	return e.runCLIWithEnv(t, nil, args...)
}

func (e *xtwinEnv) runCLIWithEnv(t *testing.T, extraEnv map[string]string, args ...string) cliResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	fullArgs := make([]string, 0, len(args)+2)
	fullArgs = append(fullArgs, "-w", e.wsDir)
	fullArgs = append(fullArgs, args...)

	cmd := exec.CommandContext(ctx, e.binPath, fullArgs...)
	cmd.Env = e.buildEnv(extraEnv)

	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			t.Fatalf("execute %s %v failed: %v (stderr=%s)", e.binPath, fullArgs, err, stderrBuf.String())
		}
	}

	stdoutStr := stdoutBuf.String()
	stderrStr := stderrBuf.String()

	var parsed map[string]any
	trimmed := strings.TrimSpace(stdoutStr)
	if strings.HasPrefix(trimmed, "{") {
		_ = json.Unmarshal([]byte(trimmed), &parsed)
	}

	return cliResult{
		ExitCode: exitCode,
		Stdout:   stdoutStr,
		Stderr:   stderrStr,
		RawJSON:  parsed,
	}
}

func (e *xtwinEnv) buildEnv(extraEnv map[string]string) []string {
	strippedPrefixes := []string{
		"XTWIN_",
		"DWS_",
		"FEISHU_",
		"TELEGRAM_",
		"MULTICA_",
		"LARK_CLI_COMMAND=",
		"PI_CLI_COMMAND=",
		"OPENAI_API_KEY=",
		"GITHUB_TOKEN=",
		"GITLAB_TOKEN=",
		"GITCODE_TOKEN=",
		"DINGTALK_DEFAULT_CHAT_ID=",
	}

	merged := make(map[string]string)
	order := make([]string, 0, len(os.Environ())+len(e.env)+len(extraEnv))

	for _, kv := range os.Environ() {
		skip := false
		for _, pfx := range strippedPrefixes {
			if strings.HasPrefix(kv, pfx) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if _, seen := merged[k]; !seen {
			order = append(order, k)
		}
		merged[k] = v
	}

	for k, v := range e.env {
		if _, seen := merged[k]; !seen {
			order = append(order, k)
		}
		merged[k] = v
	}
	for k, v := range extraEnv {
		if _, seen := merged[k]; !seen {
			order = append(order, k)
		}
		merged[k] = v
	}

	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, k+"="+merged[k])
	}
	return out
}

func (e *xtwinEnv) openDB(t *testing.T) *sql.DB {
	t.Helper()
	dbPath := filepath.Join(e.wsDir, "data", "xtwin.db")
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)", dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open sqlite db %s: %v", dbPath, err)
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		t.Fatalf("ping sqlite db %s: %v", dbPath, err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})
	return db
}

func (e *xtwinEnv) execSQL(t *testing.T, query string, args ...any) {
	t.Helper()
	db := e.openDB(t)
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, query, args...); err != nil {
		t.Fatalf("exec SQL %q: %v", query, err)
	}
}

func (e *xtwinEnv) queryScalarString(t *testing.T, query string, args ...any) string {
	t.Helper()
	db := e.openDB(t)
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var val string
	if err := db.QueryRowContext(ctx, query, args...).Scan(&val); err != nil {
		t.Fatalf("query scalar string %q: %v", query, err)
	}
	return val
}

func (e *xtwinEnv) queryScalarInt(t *testing.T, query string, args ...any) int {
	t.Helper()
	db := e.openDB(t)
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var val int
	if err := db.QueryRowContext(ctx, query, args...).Scan(&val); err != nil {
		t.Fatalf("query scalar int %q: %v", query, err)
	}
	return val
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (e *xtwinEnv) startServe(t *testing.T, extraArgs ...string) (baseURL string, stop func()) {
	t.Helper()
	baseURL, _, stop = e.startServeWithLogs(t, extraArgs...)
	return baseURL, stop
}

func (e *xtwinEnv) startServeWithLogs(t *testing.T, extraArgs ...string) (baseURL string, logs func() string, stop func()) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate free loopback port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	args := make([]string, 0, 5+len(extraArgs))
	args = append(args, "-w", e.wsDir, "serve", "--web", "--web-addr", addr)
	args = append(args, extraArgs...)

	cmd := exec.Command(e.binPath, args...)
	cmd.Env = e.buildEnv(nil)
	var outBuf syncBuffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &outBuf

	if err := cmd.Start(); err != nil {
		t.Fatalf("start xtwin serve: %v", err)
	}

	var waitErr error
	waitDone := make(chan struct{})
	go func() {
		waitErr = cmd.Wait()
		close(waitDone)
	}()

	var stopOnce sync.Once
	stop = func() {
		stopOnce.Do(func() {
			if cmd.Process != nil {
				_ = cmd.Process.Signal(syscall.SIGTERM)
			}
			select {
			case <-waitDone:
			case <-time.After(5 * time.Second):
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				<-waitDone
			}
		})
	}
	t.Cleanup(stop)

	baseURL = "http://" + addr
	healthURL := baseURL + "/healthz"
	client := &http.Client{Timeout: 1 * time.Second}
	deadline := time.Now().Add(10 * time.Second)

	for time.Now().Before(deadline) {
		select {
		case <-waitDone:
			t.Fatalf("xtwin serve exited prematurely (%v); output:\n%s", waitErr, outBuf.String())
		default:
		}

		reqCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		req, reqErr := http.NewRequestWithContext(reqCtx, http.MethodGet, healthURL, http.NoBody)
		if reqErr != nil {
			cancel()
			t.Fatalf("build healthz request: %v", reqErr)
		}
		resp, doErr := client.Do(req)
		cancel()
		if doErr == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return baseURL, outBuf.String, stop
			}
		}
		time.Sleep(50 * time.Millisecond)
	}

	stop()
	t.Fatalf("timed out waiting for %s; output:\n%s", healthURL, outBuf.String())
	return "", nil, nil
}

func (e *xtwinEnv) initBareGitRepo(t *testing.T) (bareDir string, workClone string) {
	t.Helper()
	bareDir = filepath.Join(t.TempDir(), "remote.git")
	workClone = filepath.Join(t.TempDir(), "work-clone")

	runGit := func(dir string, args ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		fullArgs := append([]string{"-c", "commit.gpgsign=false"}, args...)
		cmd := exec.CommandContext(ctx, "git", fullArgs...)
		if dir != "" {
			cmd.Dir = dir
		}
		gitEnv := make([]string, 0, len(os.Environ())+7)
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "GIT_CONFIG_") ||
				strings.HasPrefix(kv, "GIT_TERMINAL_PROMPT=") ||
				strings.HasPrefix(kv, "GIT_DIR=") ||
				strings.HasPrefix(kv, "GIT_WORK_TREE=") {
				continue
			}
			gitEnv = append(gitEnv, kv)
		}
		cmd.Env = append(gitEnv,
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_SYSTEM=/dev/null",
			"GIT_TERMINAL_PROMPT=0",
			"GIT_AUTHOR_NAME=XTwin E2E",
			"GIT_AUTHOR_EMAIL=e2e@xtwin.local",
			"GIT_COMMITTER_NAME=XTwin E2E",
			"GIT_COMMITTER_EMAIL=e2e@xtwin.local",
		)
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		if err := cmd.Run(); err != nil {
			t.Fatalf("git %v (dir=%s) failed: %v\n%s", fullArgs, dir, err, out.String())
		}
	}

	runGit("", "-c", "init.defaultBranch=main", "init", "--bare", bareDir)
	runGit("", "clone", bareDir, workClone)
	runGit(workClone, "checkout", "-B", "main")
	runGit(workClone, "config", "user.name", "XTwin E2E")
	runGit(workClone, "config", "user.email", "e2e@xtwin.local")

	readmePath := filepath.Join(workClone, "README.md")
	if err := os.WriteFile(readmePath, []byte("# XTwin E2E Knowledge Vault\n"), 0o600); err != nil {
		t.Fatalf("write initial README.md: %v", err)
	}
	runGit(workClone, "add", "README.md")
	runGit(workClone, "commit", "-m", "chore: initial commit")
	runGit(workClone, "push", "-u", "origin", "main")
	runGit(bareDir, "symbolic-ref", "HEAD", "refs/heads/main")

	return bareDir, workClone
}

func (e *xtwinEnv) writeFakeExecutable(t *testing.T, name, scriptBody string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(scriptBody), 0o755); err != nil {
		t.Fatalf("write fake executable %s: %v", p, err)
	}
	if err := os.Chmod(p, 0o755); err != nil {
		t.Fatalf("chmod fake executable %s: %v", p, err)
	}
	return p
}

func assertJSONOK(t *testing.T, res cliResult) {
	t.Helper()
	if res.ExitCode != 0 {
		t.Fatalf("expected exit code 0, got %d\nstdout:\n%s\nstderr:\n%s", res.ExitCode, res.Stdout, res.Stderr)
	}
	if res.RawJSON == nil {
		t.Fatalf("expected JSON stdout, got:\n%s", res.Stdout)
	}
	okVal, hasOK := res.RawJSON["ok"].(bool)
	if !hasOK || !okVal {
		t.Fatalf("expected ok=true in JSON response, got: %v\nstdout:\n%s", res.RawJSON["ok"], res.Stdout)
	}
	codeNum, hasCode := jsonAsInt(res.RawJSON["code"])
	if !hasCode || codeNum != 0 {
		t.Fatalf("expected code=0 in JSON response, got: %v\nstdout:\n%s", res.RawJSON["code"], res.Stdout)
	}
}

func assertJSONError(t *testing.T, res cliResult, expectedCode, expectedExitCode int) {
	t.Helper()
	if res.ExitCode != expectedExitCode {
		t.Fatalf("expected exit code %d, got %d\nstdout:\n%s\nstderr:\n%s", expectedExitCode, res.ExitCode, res.Stdout, res.Stderr)
	}
	if res.RawJSON == nil {
		t.Fatalf("expected JSON error stdout, got:\n%s", res.Stdout)
	}
	okVal, hasOK := res.RawJSON["ok"].(bool)
	if !hasOK || okVal {
		t.Fatalf("expected ok=false in JSON error response, got: %v\nstdout:\n%s", res.RawJSON["ok"], res.Stdout)
	}
	codeNum, hasCode := jsonAsInt(res.RawJSON["code"])
	if !hasCode || codeNum != expectedCode {
		t.Fatalf("expected error code %d, got: %v\nstdout:\n%s", expectedCode, res.RawJSON["code"], res.Stdout)
	}
}

func jsonAsInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	default:
		return 0, false
	}
}
