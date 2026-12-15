package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const (
	defaultSSHExecTimeout = 30 * time.Second
	maxSSHOutputBytes     = 2 * 1024 * 1024
)

// SSHExecResult summarizes one allowlisted direct `ssh_exec` or ping invocation.
type SSHExecResult struct {
	Host       string   `json:"host"`
	Command    string   `json:"command"`
	Args       []string `json:"args,omitempty"`
	ExitCode   int      `json:"exit_code"`
	Stdout     string   `json:"stdout"`
	Stderr     string   `json:"stderr"`
	DurationMS int64    `json:"duration_ms"`
	Truncated  bool     `json:"truncated,omitempty"`
}

type boundedBuffer struct {
	limit     int
	buf       bytes.Buffer
	truncated bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.limit <= 0 {
		b.truncated = true
		return len(p), nil
	}
	rem := b.limit - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = b.buf.Write(p[:rem])
			b.truncated = true
		} else {
			_, _ = b.buf.Write(p)
		}
	} else {
		b.truncated = true
	}
	return len(p), nil
}

// ValidateAllowedSSHCommand verifies fail-closed that cmdName is in cfg.AllowedCommands and all tokens are safe.
func ValidateAllowedSSHCommand(cfg config.RemoteNodeConfig, cmdName string, args []string) error {
	if cfg.EffectiveTransport() != config.RemoteNodeTransportSSHExec {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("ssh_exec requires remote node transport=%s (got %s)", config.RemoteNodeTransportSSHExec, cfg.EffectiveTransport()))
	}
	cleanCmd := strings.TrimSpace(cmdName)
	if cleanCmd == "" || strings.HasPrefix(cleanCmd, "-") || strings.ContainsAny(cleanCmd, " \t\r\n\x00") {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid ssh_exec command %q", cmdName))
	}
	if len(cfg.AllowedCommands) == 0 {
		return errcode.ErrSecurityHighRisk.WithMsg("ssh_exec node has empty allowed_commands allowlist")
	}
	allowed := false
	for _, item := range cfg.AllowedCommands {
		if strings.TrimSpace(item) == cleanCmd {
			allowed = true
			break
		}
	}
	if !allowed {
		return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("command %q is not in remote node allowed_commands allowlist", cleanCmd))
	}
	for i, arg := range args {
		if strings.ContainsRune(arg, '\x00') {
			return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("argument[%d] contains null byte", i))
		}
	}
	return nil
}

// BuildSSHPingArgs constructs hardened parameterized `ssh` arguments to run remote `true`.
func BuildSSHPingArgs(cfg config.RemoteNodeConfig) ([]string, error) {
	args, dest, err := buildHardenedSSHBaseArgs(cfg)
	if err != nil {
		return nil, err
	}
	args = append(args, "--", dest, "true")
	return args, nil
}

// BuildSSHExecArgs constructs hardened parameterized `ssh` arguments executing an allowlisted remote command.
// Remote command and arguments are individually single-quoted without wrapping in `sh -c`.
func BuildSSHExecArgs(cfg config.RemoteNodeConfig, cmdName string, cmdArgs []string) ([]string, error) {
	if err := ValidateAllowedSSHCommand(cfg, cmdName, cmdArgs); err != nil {
		return nil, err
	}
	args, dest, err := buildHardenedSSHBaseArgs(cfg)
	if err != nil {
		return nil, err
	}
	cleanCmd := strings.TrimSpace(cmdName)
	args = append(args, "--", dest, shellSingleQuote(cleanCmd))
	for _, a := range cmdArgs {
		args = append(args, shellSingleQuote(a))
	}
	return args, nil
}

// PingSSHNode probes connectivity to an `ssh_exec` (or SSH-backed) node via remote `true`.
func PingSSHNode(ctx context.Context, cfg config.RemoteNodeConfig, timeout time.Duration) (SSHExecResult, error) {
	hostLabel := strings.TrimSpace(cfg.Host)
	if len(cfg.Command) > 0 {
		if hostLabel == "" {
			hostLabel = "local-command"
		}
		return runExecProcess(ctx, hostLabel, "true", nil, cfg.Command[0], append(append([]string(nil), cfg.Command[1:]...), "true"), timeout)
	}
	args, err := BuildSSHPingArgs(cfg)
	if err != nil {
		return SSHExecResult{Host: hostLabel, Command: "true", ExitCode: 1}, err
	}
	ensureSSHControlDir(cfg.ControlPath)
	return runExecProcess(ctx, hostLabel, "true", nil, "ssh", args, timeout)
}

// ExecAllowedSSHCommand runs a strictly allowlisted command on an `ssh_exec` node with bounded timeout and output.
func ExecAllowedSSHCommand(ctx context.Context, cfg config.RemoteNodeConfig, cmdName string, cmdArgs []string, timeout time.Duration) (SSHExecResult, error) {
	if err := ValidateAllowedSSHCommand(cfg, cmdName, cmdArgs); err != nil {
		return SSHExecResult{Host: strings.TrimSpace(cfg.Host), Command: strings.TrimSpace(cmdName), Args: append([]string(nil), cmdArgs...), ExitCode: 1}, err
	}
	cleanCmd := strings.TrimSpace(cmdName)
	hostLabel := strings.TrimSpace(cfg.Host)
	if len(cfg.Command) > 0 {
		if hostLabel == "" {
			hostLabel = "local-command"
		}
		procArgs := append(append([]string(nil), cfg.Command[1:]...), cleanCmd)
		procArgs = append(procArgs, cmdArgs...)
		return runExecProcess(ctx, hostLabel, cleanCmd, cmdArgs, cfg.Command[0], procArgs, timeout)
	}
	sshArgs, err := BuildSSHExecArgs(cfg, cleanCmd, cmdArgs)
	if err != nil {
		return SSHExecResult{Host: hostLabel, Command: cleanCmd, Args: append([]string(nil), cmdArgs...), ExitCode: 1}, err
	}
	ensureSSHControlDir(cfg.ControlPath)
	return runExecProcess(ctx, hostLabel, cleanCmd, cmdArgs, "ssh", sshArgs, timeout)
}

func runExecProcess(ctx context.Context, hostLabel, cmdName string, cmdArgs []string, bin string, procArgs []string, timeout time.Duration) (SSHExecResult, error) {
	if timeout <= 0 {
		timeout = defaultSSHExecTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	cmd := exec.CommandContext(runCtx, bin, procArgs...)
	outBuf := &boundedBuffer{limit: maxSSHOutputBytes}
	errBuf := &boundedBuffer{limit: maxSSHOutputBytes}
	cmd.Stdout = outBuf
	cmd.Stderr = errBuf

	err := cmd.Run()
	elapsedMS := time.Since(start).Milliseconds()

	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
		}
	}

	res := SSHExecResult{
		Host:       hostLabel,
		Command:    cmdName,
		Args:       append([]string(nil), cmdArgs...),
		ExitCode:   exitCode,
		Stdout:     logger.RedactSecrets(outBuf.buf.String()),
		Stderr:     logger.RedactSecrets(errBuf.buf.String()),
		DurationMS: elapsedMS,
		Truncated:  outBuf.truncated || errBuf.truncated,
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return res, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("%s timed out after %s", cmdName, timeout)).Wrap(runCtx.Err())
	}
	if err != nil {
		return res, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("remote command %q failed with exit code %d", cmdName, exitCode)).Wrap(err)
	}
	return res, nil
}
