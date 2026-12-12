package node

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestHelperProcessNodeTask(t *testing.T) {
	mode := os.Getenv("XTWIN_TEST_TASK_MODE")
	if mode == "" {
		return
	}
	switch mode {
	case "two-phase":
		startedFile := os.Getenv("XTWIN_TEST_STARTED_FILE")
		proceedFile := os.Getenv("XTWIN_TEST_PROCEED_FILE")
		_, _ = fmt.Fprintln(os.Stdout, "phase-1-stdout")
		_, _ = fmt.Fprintln(os.Stderr, "phase-1-stderr")
		if startedFile != "" {
			_ = os.WriteFile(startedFile, []byte("started\n"), 0o600)
		}
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if proceedFile == "" {
				break
			}
			if _, err := os.Stat(proceedFile); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		_, _ = fmt.Fprintln(os.Stdout, "phase-2-stdout")
		_, _ = fmt.Fprintln(os.Stdout, `{"type":"usage","model":"gpt-4o","usage":{"prompt_tokens":120,"completion_tokens":45,"cache_read_tokens":20,"total_tokens":165,"cost_usd":0.0123}}`)
		os.Exit(0)

	case "flood":
		for i := 0; i < 40; i++ {
			_, _ = fmt.Fprintf(os.Stdout, "line-%02d-0123456789abcdef\n", i)
		}
		os.Exit(0)

	case "sleep":
		startedFile := os.Getenv("XTWIN_TEST_STARTED_FILE")
		if startedFile != "" {
			_ = os.WriteFile(startedFile, []byte("sleeping\n"), 0o600)
		}
		time.Sleep(30 * time.Second)
		os.Exit(0)

	case "envcheck":
		_, _ = fmt.Fprintf(os.Stdout, "SAFE=%s\nLD=%s\nDYLD=%s\nNODE=%s\n",
			os.Getenv("XTWIN_SAFE_TEST_VAR"),
			os.Getenv("LD_PRELOAD"),
			os.Getenv("DYLD_INSERT_LIBRARIES"),
			os.Getenv("NODE_OPTIONS"),
		)
		os.Exit(0)
	}
	os.Exit(2)
}

func shortSocketPath(t *testing.T, name string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "xtn-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(dir)
	})
	return filepath.Join(dir, name)
}

func startTestUnixNodeServer(t *testing.T, sockPath string, opts ServerOptions) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- ServeUnixSocket(ctx, sockPath, opts)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Lstat(sockPath); err == nil {
			cli, cErr := NewClient("probe", config.RemoteNodeConfig{UnixSocket: sockPath})
			if cErr == nil {
				pingCtx, pCancel := context.WithTimeout(context.Background(), time.Second)
				_, pErr := cli.Ping(pingCtx)
				pCancel()
				_ = cli.Close()
				if pErr == nil {
					break
				}
			}
		}
		select {
		case srvErr := <-errCh:
			cancel()
			t.Fatalf("ServeUnixSocket exited early: %v", srvErr)
		case <-time.After(20 * time.Millisecond):
		}
	}

	t.Cleanup(func() {
		cancel()
		select {
		case srvErr := <-errCh:
			if srvErr != nil && !errors.Is(srvErr, context.Canceled) {
				t.Errorf("ServeUnixSocket returned error: %v", srvErr)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("timed out waiting for ServeUnixSocket shutdown")
		}
	})
	return cancel
}

func TestUnixSocketPermissionsSymlinkContainmentAndPeerUID(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("unix-ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape.txt")); err != nil {
		t.Fatal(err)
	}

	sockPath := shortSocketPath(t, "n.sock")
	startTestUnixNodeServer(t, sockPath, ServerOptions{
		AllowedRoot: root,
		Readonly:    true,
	})

	fi, err := os.Lstat(sockPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSocket == 0 || fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 unix socket, got mode=%v perm=%#o", fi.Mode(), fi.Mode().Perm())
	}

	cli, err := NewClient("local-ro", config.RemoteNodeConfig{UnixSocket: sockPath, Readonly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cli.Close() }()

	ping, err := cli.Ping(ctx)
	if err != nil || !ping.OK || ping.Transport != "unix" || !ping.Readonly {
		t.Fatalf("unexpected unix ping result: res=%+v err=%v", ping, err)
	}

	rf, err := cli.ReadFile(ctx, "hello.txt", 0, 64)
	if err != nil || rf.Content != "unix-ok" {
		t.Fatalf("ReadFile over unix socket failed: res=%+v err=%v", rf, err)
	}
	if _, symErr := cli.ReadFile(ctx, "escape.txt", 0, 64); symErr == nil {
		t.Fatal("expected symlink escape rejected over unix socket")
	}

	// Symlinked socket path must be rejected by server & client.
	linkDir, err := os.MkdirTemp("", "xtl-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(linkDir) })
	sockLink := filepath.Join(linkDir, "link.sock")
	if err := os.Symlink(sockPath, sockLink); err != nil {
		t.Fatal(err)
	}
	badCli, err := NewClient("sym-sock", config.RemoteNodeConfig{UnixSocket: sockLink})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = badCli.Close() }()
	if _, pErr := badCli.Ping(ctx); !errors.Is(pErr, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected symlink unix socket rejected with ErrSecurityHighRisk, got %v", pErr)
	}

	// Symlinked parent directory must be rejected by ServeUnixSocket.
	symParent := filepath.Join(linkDir, "symparent")
	if err := os.Symlink(t.TempDir(), symParent); err != nil {
		t.Fatal(err)
	}
	if srvErr := ServeUnixSocket(ctx, filepath.Join(symParent, "bad.sock"), ServerOptions{AllowedRoot: root}); !errors.Is(srvErr, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected symlinked socket parent rejected with ErrSecurityHighRisk, got %v", srvErr)
	}

	// Overly permissive socket permissions (0660) must be rejected by client.
	if err := os.Chmod(sockPath, 0o660); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(sockPath, 0o600) }()
	permCli, err := NewClient("perm-sock", config.RemoteNodeConfig{UnixSocket: sockPath})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = permCli.Close() }()
	if _, pErr := permCli.Ping(ctx); !errors.Is(pErr, errcode.ErrSecurityHighRisk) {
		t.Fatalf("expected 0660 unix socket rejected with ErrSecurityHighRisk, got %v", pErr)
	}
}

func TestUnixSocketDetachedTaskDisconnectReattachAndUsage(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	startedFile := filepath.Join(root, "started.flag")
	proceedFile := filepath.Join(root, "proceed.flag")

	sockPath := shortSocketPath(t, "t.sock")
	startTestUnixNodeServer(t, sockPath, ServerOptions{
		AllowedRoot: root,
	})

	// Client 1 starts the detached task and reads phase-1 output, then disconnects!
	cli1, err := NewClient("local", config.RemoteNodeConfig{UnixSocket: sockPath})
	if err != nil {
		t.Fatal(err)
	}
	startRes, err := cli1.TaskStart(ctx, TaskStartParams{
		Handle:  "job-reattach-1",
		Command: os.Args[0],
		Args:    []string{"-test.run=^TestHelperProcessNodeTask$"},
		CWD:     root,
		Env: map[string]string{
			"XTWIN_TEST_TASK_MODE":    "two-phase",
			"XTWIN_TEST_STARTED_FILE": startedFile,
			"XTWIN_TEST_PROCEED_FILE": proceedFile,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if startRes.Handle != "job-reattach-1" || startRes.Status != TaskStateRunning || startRes.PID <= 0 {
		t.Fatalf("unexpected TaskStartResult: %+v", startRes)
	}

	// Idempotent start with the same handle returns the existing running task without spawning a second process.
	dupRes, err := cli1.TaskStart(ctx, TaskStartParams{
		Handle:  "job-reattach-1",
		Command: os.Args[0],
		Args:    []string{"-test.run=^TestHelperProcessNodeTask$"},
	})
	if err != nil || !dupRes.Reused || dupRes.PID != startRes.PID {
		t.Fatalf("expected idempotent TaskStart reuse, got res=%+v err=%v", dupRes, err)
	}

	var phase1Out strings.Builder
	var seq1 int64
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		att, aErr := cli1.TaskAttach(ctx, TaskAttachParams{
			Handle:   startRes.Handle,
			AfterSeq: seq1,
			WaitMS:   500,
		})
		if aErr != nil {
			t.Fatal(aErr)
		}
		for _, ch := range att.Chunks {
			phase1Out.WriteString(ch.Data)
		}
		seq1 = att.NextSeq
		if strings.Contains(phase1Out.String(), "phase-1-stdout") && strings.Contains(phase1Out.String(), "phase-1-stderr") {
			break
		}
	}
	if !strings.Contains(phase1Out.String(), "phase-1-stdout") || !strings.Contains(phase1Out.String(), "phase-1-stderr") {
		t.Fatalf("did not receive phase-1 output before disconnect: %q", phase1Out.String())
	}

	// Simulate client disconnect (e.g. xtwin serve stopping).
	_ = cli1.Close()

	// Unblock the detached subprocess while NO client is connected!
	if err := os.WriteFile(proceedFile, []byte("go\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Restarted Client 2 connects to the same Unix socket and re-attaches by handle.
	cli2, err := NewClient("local", config.RemoteNodeConfig{UnixSocket: sockPath})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cli2.Close() }()

	// Drain from seq1 (incremental) AND also verify AfterSeq=0 still retains full output!
	var tailOut strings.Builder
	curSeq := seq1
	var finalRes TaskAttachResult
	for time.Now().Before(time.Now().Add(5 * time.Second)) {
		att, aErr := cli2.TaskAttach(ctx, TaskAttachParams{
			Handle:   startRes.Handle,
			AfterSeq: curSeq,
			WaitMS:   1000,
		})
		if aErr != nil {
			t.Fatal(aErr)
		}
		for _, ch := range att.Chunks {
			tailOut.WriteString(ch.Data)
		}
		curSeq = att.NextSeq
		if att.Completed {
			finalRes = att
			break
		}
	}
	if !finalRes.Completed || finalRes.Status != TaskStateSucceeded || finalRes.ExitCode != 0 {
		t.Fatalf("expected succeeded completion after reattach, got %+v", finalRes)
	}
	if !strings.Contains(tailOut.String(), "phase-2-stdout") {
		t.Fatalf("expected phase-2-stdout after reattach, got %q", tailOut.String())
	}
	if finalRes.Usage == nil || finalRes.Usage.PromptTokens != 120 || finalRes.Usage.CompletionTokens != 45 || finalRes.Model != "gpt-4o" {
		t.Fatalf("expected extracted usage metrics after reattach, got usage=%+v model=%q", finalRes.Usage, finalRes.Model)
	}

	// Full replay from AfterSeq=0 on a third client still drains phase-1 + phase-2 from the ring buffer.
	fullReplay, err := cli2.TaskAttach(ctx, TaskAttachParams{
		Handle:   startRes.Handle,
		AfterSeq: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	var fullBuf strings.Builder
	for _, ch := range fullReplay.Chunks {
		fullBuf.WriteString(ch.Data)
	}
	if !strings.Contains(fullBuf.String(), "phase-1-stdout") || !strings.Contains(fullBuf.String(), "phase-2-stdout") {
		t.Fatalf("expected full ring buffer replay from AfterSeq=0, got %q", fullBuf.String())
	}
}

func TestUnixSocketTaskRingBufferEvictionAndCancel(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	sockPath := shortSocketPath(t, "r.sock")
	startTestUnixNodeServer(t, sockPath, ServerOptions{
		AllowedRoot:     root,
		TaskBufferBytes: 128,
	})

	cli, err := NewClient("local", config.RemoteNodeConfig{UnixSocket: sockPath})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cli.Close() }()

	// 1. Ring-buffer eviction when output exceeds 128 bytes.
	floodRes, err := cli.TaskStart(ctx, TaskStartParams{
		Command: os.Args[0],
		Args:    []string{"-test.run=^TestHelperProcessNodeTask$"},
		CWD:     root,
		Env: map[string]string{
			"XTWIN_TEST_TASK_MODE": "flood",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var att TaskAttachResult
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		att, err = cli.TaskAttach(ctx, TaskAttachParams{Handle: floodRes.Handle, AfterSeq: 0, WaitMS: 1000})
		if err != nil {
			t.Fatal(err)
		}
		if att.Completed {
			break
		}
	}
	if !att.Completed || !att.Truncated || att.DroppedBytes <= 0 || att.BufferedBytes > 128 {
		t.Fatalf("expected bounded ring buffer eviction, got truncated=%v dropped=%d buffered=%d total=%d",
			att.Truncated, att.DroppedBytes, att.BufferedBytes, att.TotalBytes)
	}

	// 2. Cancel running task cleanly.
	startedFile := filepath.Join(root, "sleep-started.flag")
	sleepRes, err := cli.TaskStart(ctx, TaskStartParams{
		Command: os.Args[0],
		Args:    []string{"-test.run=^TestHelperProcessNodeTask$"},
		CWD:     root,
		Env: map[string]string{
			"XTWIN_TEST_TASK_MODE":    "sleep",
			"XTWIN_TEST_STARTED_FILE": startedFile,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	waitDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(waitDeadline) {
		if _, statErr := os.Stat(startedFile); statErr == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancelRes, err := cli.TaskCancel(ctx, TaskCancelParams{Handle: sleepRes.Handle, Reason: "operator abort"})
	if err != nil || !cancelRes.Canceled || cancelRes.AlreadyDone {
		t.Fatalf("expected TaskCancel success, got res=%+v err=%v", cancelRes, err)
	}

	var statusAfter TaskStatusResult
	waitDone := time.Now().Add(5 * time.Second)
	for time.Now().Before(waitDone) {
		statusAfter, err = cli.TaskStatus(ctx, sleepRes.Handle)
		if err != nil {
			t.Fatal(err)
		}
		if statusAfter.Completed {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !statusAfter.Completed || statusAfter.Status != TaskStateCanceled {
		t.Fatalf("expected canceled terminal state, got %+v", statusAfter)
	}

	secondCancel, err := cli.TaskCancel(ctx, TaskCancelParams{Handle: sleepRes.Handle})
	if err != nil || !secondCancel.AlreadyDone || secondCancel.Canceled {
		t.Fatalf("expected second TaskCancel to report AlreadyDone=true, got res=%+v err=%v", secondCancel, err)
	}
}

func TestUnixSocketTaskReadonlyAndLockdown(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	// Readonly host rejects task_start and task_cancel.
	roSock := shortSocketPath(t, "ro.sock")
	startTestUnixNodeServer(t, roSock, ServerOptions{
		AllowedRoot: root,
		Readonly:    true,
	})
	roCli, err := NewClient("ro", config.RemoteNodeConfig{UnixSocket: roSock})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = roCli.Close() }()
	if _, startErr := roCli.TaskStart(ctx, TaskStartParams{Command: os.Args[0]}); !errors.Is(startErr, errcode.ErrUnauthorized) {
		t.Fatalf("expected readonly task_start rejected with ErrUnauthorized, got %v", startErr)
	}
	if _, cancelErr := roCli.TaskCancel(ctx, TaskCancelParams{Handle: "x"}); !errors.Is(cancelErr, errcode.ErrUnauthorized) {
		t.Fatalf("expected readonly task_cancel rejected with ErrUnauthorized, got %v", cancelErr)
	}

	// Writable host strips dangerous loader/runtime env vars via PrepareSubprocessLockdown.
	rwSock := shortSocketPath(t, "rw.sock")
	startTestUnixNodeServer(t, rwSock, ServerOptions{
		AllowedRoot: root,
	})
	rwCli, err := NewClient("rw", config.RemoteNodeConfig{UnixSocket: rwSock})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rwCli.Close() }()

	res, err := rwCli.TaskStart(ctx, TaskStartParams{
		Command: os.Args[0],
		Args:    []string{"-test.run=^TestHelperProcessNodeTask$"},
		CWD:     root,
		Env: map[string]string{
			"XTWIN_TEST_TASK_MODE":  "envcheck",
			"XTWIN_SAFE_TEST_VAR":   "preserved",
			"LD_PRELOAD":            "/tmp/evil.so",
			"DYLD_INSERT_LIBRARIES": "/tmp/evil.dylib",
			"NODE_OPTIONS":          "--require=/tmp/evil.js",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	var seq int64
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		att, aErr := rwCli.TaskAttach(ctx, TaskAttachParams{Handle: res.Handle, AfterSeq: seq, WaitMS: 1000})
		if aErr != nil {
			t.Fatal(aErr)
		}
		for _, ch := range att.Chunks {
			out.WriteString(ch.Data)
		}
		seq = att.NextSeq
		if att.Completed {
			break
		}
	}
	got := out.String()
	if !strings.Contains(got, "SAFE=preserved") || !strings.Contains(got, "LD=\n") || !strings.Contains(got, "DYLD=\n") || !strings.Contains(got, "NODE=\n") {
		t.Fatalf("expected dangerous env stripped and safe env preserved, got %q", got)
	}
}
