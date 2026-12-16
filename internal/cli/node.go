package cli

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/node"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
)

func (a *app) newNodeCmd() *cobra.Command {
	var (
		stdioFlag            bool
		unixSocket           string
		allowedRoot          string
		allowedRepoRoots     []string
		allowedWorktreeRoots []string
		allowedTaskCommands  []string
		readonly             bool
	)
	cmd := &cobra.Command{
		Use:   "node",
		Short: "Operate configured remote_nodes or run XTwin controlled node host (--stdio | --unix-socket <path>)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			trimmedSock := strings.TrimSpace(unixSocket)
			if stdioFlag && trimmedSock != "" {
				return errcode.ErrParamInvalid.
					WithMsg("cannot specify both --stdio and --unix-socket").
					WithHint("choose either '--stdio' for SSH/stdio RPC or '--unix-socket <path>' for local socket hosting")
			}
			if !stdioFlag && trimmedSock == "" {
				return errcode.ErrParamMissing.
					WithMsg("xtwin node requires --stdio or --unix-socket").
					WithHint("invoke 'xtwin node --stdio --allowed-root /path/to/dir' or 'xtwin node --unix-socket /path/to/node.sock --allowed-root /path/to/dir'")
			}
			if strings.TrimSpace(allowedRoot) == "" && len(allowedRepoRoots) == 0 && len(allowedWorktreeRoots) == 0 {
				return errcode.ErrParamMissing.
					WithMsg("--allowed-root or --allowed-repo-roots/--allowed-worktree-roots is required when running xtwin node")
			}
			opts := node.ServerOptions{
				AllowedRoot:          allowedRoot,
				AllowedRepoRoots:     allowedRepoRoots,
				AllowedWorktreeRoots: allowedWorktreeRoots,
				Readonly:             readonly,
				UnixSocket:           trimmedSock,
				AllowedTaskCommands:  allowedTaskCommands,
			}
			if trimmedSock != "" {
				return node.ServeUnixSocket(cmd.Context(), trimmedSock, opts)
			}
			return node.ServeStdio(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), opts)
		},
	}
	cmd.Flags().BoolVar(&stdioFlag, "stdio", false, "Serve NDJSON-RPC 2.0 over stdin/stdout")
	cmd.Flags().StringVar(&unixSocket, "unix-socket", "", "Serve NDJSON-RPC 2.0 over a local 0600 Unix domain socket with detached task retention")
	cmd.Flags().StringVar(&allowedRoot, "allowed-root", "", "Legacy single confined directory root for all fs.*, git.*, and node.task_* operations")
	cmd.Flags().StringSliceVar(&allowedRepoRoots, "allowed-repo-roots", nil, "Read-only confined repository roots for inspection and base repos")
	cmd.Flags().StringSliceVar(&allowedWorktreeRoots, "allowed-worktree-roots", nil, "Writable confined worktree roots for worktree creation, cleanup, and hosted tasks")
	cmd.Flags().StringSliceVar(&allowedTaskCommands, "allowed-task-commands", nil, "Optional executable allowlist for node.task_start")
	cmd.Flags().BoolVar(&readonly, "readonly", false, "Block mutating git and detached task operations")

	cmd.AddCommand(
		a.newNodeListCmd(),
		a.newNodePingCmd(),
		a.newNodeLSCmd(),
		a.newNodeReadCmd(),
		a.newNodePullCmd(),
		a.newNodeExecCmd(),
	)
	return cmd
}

func (a *app) resolveConfiguredRemoteNode(name string) (*config.Config, string, config.RemoteNodeConfig, error) {
	cfg, err := config.Load(a.workspaceDir, a.configPath)
	if err != nil {
		return nil, "", config.RemoteNodeConfig{}, err
	}
	nodeName := strings.TrimSpace(name)
	if nodeName == "" {
		return nil, "", config.RemoteNodeConfig{}, errcode.ErrParamMissing.WithMsg("remote node name is required")
	}
	rn, ok := cfg.RemoteNodes[nodeName]
	if !ok {
		names := make([]string, 0, len(cfg.RemoteNodes))
		for k := range cfg.RemoteNodes {
			names = append(names, k)
		}
		sort.Strings(names)
		hint := "configure remote_nodes.<name> in config.yaml or config.local.yaml"
		if len(names) > 0 {
			hint = "configured remote_nodes: " + strings.Join(names, ", ")
		}
		return nil, "", config.RemoteNodeConfig{}, errcode.ErrParamInvalid.
			WithMsg(fmt.Sprintf("remote node %q not found in workspace config", nodeName)).
			WithHint(hint)
	}
	return cfg, nodeName, rn, nil
}

func (a *app) newNodeListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List configured remote_nodes in the workspace",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(a.workspaceDir, a.configPath)
			if err != nil {
				return err
			}
			names := make([]string, 0, len(cfg.RemoteNodes))
			for k := range cfg.RemoteNodes {
				names = append(names, k)
			}
			sort.Strings(names)
			items := make([]map[string]any, 0, len(names))
			for _, name := range names {
				rn := cfg.RemoteNodes[name]
				item := map[string]any{
					"name":      name,
					"transport": rn.EffectiveTransport(),
					"host":      rn.Host,
					"user":      rn.User,
					"port":      rn.Port,
					"readonly":  rn.Readonly,
				}
				if rn.UnixSocket != "" {
					item["unix_socket"] = rn.UnixSocket
				}
				if rn.AllowedRoot != "" {
					item["allowed_root"] = rn.AllowedRoot
				}
				if len(rn.AllowedRepoRoots) > 0 {
					item["allowed_repo_roots"] = rn.AllowedRepoRoots
				}
				if len(rn.AllowedWorktreeRoots) > 0 {
					item["allowed_worktree_roots"] = rn.AllowedWorktreeRoots
				}
				if len(rn.AllowedCommands) > 0 {
					item["allowed_commands"] = rn.AllowedCommands
				}
				items = append(items, item)
			}
			return response.OK(cmd.Context(), map[string]any{
				"count": len(items),
				"nodes": items,
			})
		},
	}
}

func (a *app) newNodePingCmd() *cobra.Command {
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "ping <node>",
		Short: "Check connectivity to a configured remote_nodes entry",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			_, nodeName, rn, err := a.resolveConfiguredRemoteNode(args[0])
			if err != nil {
				return err
			}
			if rn.EffectiveTransport() == config.RemoteNodeTransportSSHExec {
				res, pingErr := node.PingSSHNode(ctx, rn, timeout)
				if pingErr != nil {
					return pingErr
				}
				return response.OK(ctx, map[string]any{
					"node":        nodeName,
					"transport":   config.RemoteNodeTransportSSHExec,
					"host":        res.Host,
					"duration_ms": res.DurationMS,
				})
			}

			client, err := node.NewClient(nodeName, rn)
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()

			pingCtx := ctx
			if timeout > 0 {
				var cancel context.CancelFunc
				pingCtx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
			}
			res, err := client.Ping(pingCtx)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"node":                   nodeName,
				"transport":              config.RemoteNodeTransportNodeRPC,
				"rpc_transport":          res.Transport,
				"readonly":               res.Readonly,
				"allowed_root":           res.AllowedRoot,
				"allowed_repo_roots":     res.AllowedRepoRoots,
				"allowed_worktree_roots": res.AllowedWorktreeRoots,
			})
		},
	}
	cmd.Flags().DurationVar(&timeout, "timeout", 15*time.Second, "Ping timeout duration")
	return cmd
}

func (a *app) newNodeLSCmd() *cobra.Command {
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "ls <node> [path]",
		Short: "List directory entries on a node_rpc remote node within confined roots",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			_, nodeName, rn, err := a.resolveConfiguredRemoteNode(args[0])
			if err != nil {
				return err
			}
			if rn.EffectiveTransport() != config.RemoteNodeTransportNodeRPC {
				return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("node %q uses transport %q; 'xtwin node ls' requires %q", nodeName, rn.EffectiveTransport(), config.RemoteNodeTransportNodeRPC))
			}
			targetPath := "."
			if len(args) > 1 && strings.TrimSpace(args[1]) != "" {
				targetPath = args[1]
			}
			client, err := node.NewClient(nodeName, rn)
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()

			callCtx := ctx
			if timeout > 0 {
				var cancel context.CancelFunc
				callCtx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
			}
			entries, err := client.ListDir(callCtx, targetPath)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"node":    nodeName,
				"path":    targetPath,
				"count":   len(entries),
				"entries": entries,
			})
		},
	}
	cmd.Flags().DurationVar(&timeout, "timeout", 30*time.Second, "Directory listing timeout")
	return cmd
}

func (a *app) newNodeReadCmd() *cobra.Command {
	var (
		offset   int64
		maxBytes int
		timeout  time.Duration
	)
	cmd := &cobra.Command{
		Use:   "read <node> <path>",
		Short: "Read a bounded file slice on a node_rpc remote node within confined roots",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			_, nodeName, rn, err := a.resolveConfiguredRemoteNode(args[0])
			if err != nil {
				return err
			}
			if rn.EffectiveTransport() != config.RemoteNodeTransportNodeRPC {
				return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("node %q uses transport %q; 'xtwin node read' requires %q", nodeName, rn.EffectiveTransport(), config.RemoteNodeTransportNodeRPC))
			}
			client, err := node.NewClient(nodeName, rn)
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()

			callCtx := ctx
			if timeout > 0 {
				var cancel context.CancelFunc
				callCtx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
			}
			res, err := client.ReadFile(callCtx, args[1], offset, maxBytes)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"node":       nodeName,
				"path":       res.Path,
				"content":    res.Content,
				"offset":     res.Offset,
				"bytes_read": res.BytesRead,
				"total_size": res.TotalSize,
				"eof":        res.EOF,
			})
		},
	}
	cmd.Flags().Int64Var(&offset, "offset", 0, "Byte offset to start reading from")
	cmd.Flags().IntVar(&maxBytes, "max-bytes", 65536, "Maximum bytes to read")
	cmd.Flags().DurationVar(&timeout, "timeout", 30*time.Second, "File read timeout")
	return cmd
}

func (a *app) newNodeExecCmd() *cobra.Command {
	var (
		timeout      time.Duration
		cwd          string
		allowNonZero bool
	)
	cmd := &cobra.Command{
		Use:   "exec <node> -- <command> [args...]",
		Short: "Execute an allowlisted command on an ssh_exec or node_rpc remote node",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			_, nodeName, rn, err := a.resolveConfiguredRemoteNode(args[0])
			if err != nil {
				return err
			}
			cmdName := args[1]
			cmdArgs := args[2:]
			if cmdName == "--" {
				if len(cmdArgs) == 0 {
					return errcode.ErrParamMissing.WithMsg("remote command is required after '--'")
				}
				cmdName = cmdArgs[0]
				cmdArgs = cmdArgs[1:]
			}

			if rn.EffectiveTransport() == config.RemoteNodeTransportSSHExec {
				if err := node.ValidateAllowedSSHCommand(rn, cmdName, cmdArgs); err != nil {
					return err
				}
				if strings.TrimSpace(cwd) != "" {
					return errcode.ErrParamInvalid.WithMsg("--cwd is only supported for node_rpc remote nodes (ssh_exec runs remote commands directly without shell chdir)")
				}
				res, execErr := node.ExecAllowedSSHCommand(ctx, rn, cmdName, cmdArgs, timeout)
				fields := map[string]any{
					"node":        nodeName,
					"transport":   config.RemoteNodeTransportSSHExec,
					"host":        res.Host,
					"command":     res.Command,
					"args":        res.Args,
					"exit_code":   res.ExitCode,
					"stdout":      res.Stdout,
					"stderr":      res.Stderr,
					"duration_ms": res.DurationMS,
					"truncated":   res.Truncated,
				}
				if execErr == nil || allowNonZero {
					return response.OK(ctx, fields)
				}
				fields["ok"] = false
				fields["code"] = errcode.ErrExecutorFailed.Code
				fields["error"] = execErr.Error()
				_ = response.JSON(ctx, fields)
				code := res.ExitCode
				if code == 0 {
					code = 1
				}
				return &ExitError{Code: code, Printed: true, Err: execErr}
			}

			client, err := node.NewClient(nodeName, rn)
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()

			execCtx := ctx
			if timeout > 0 {
				var cancel context.CancelFunc
				execCtx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
			}
			startRes, err := client.TaskStart(execCtx, node.TaskStartParams{
				Command:    cmdName,
				Args:       cmdArgs,
				CWD:        cwd,
				TimeoutSec: int(timeout.Seconds()),
			})
			if err != nil {
				return err
			}

			var (
				stdoutBuf strings.Builder
				stderrBuf strings.Builder
				nextSeq   int64
				lastAtt   node.TaskAttachResult
			)
			for {
				att, attErr := client.TaskAttach(execCtx, node.TaskAttachParams{
					Handle:   startRes.Handle,
					AfterSeq: nextSeq,
					WaitMS:   250,
				})
				if attErr != nil {
					return attErr
				}
				for _, ch := range att.Chunks {
					switch ch.Stream {
					case "stderr":
						stderrBuf.WriteString(ch.Data)
					default:
						stdoutBuf.WriteString(ch.Data)
					}
				}
				if att.NextSeq > nextSeq {
					nextSeq = att.NextSeq
				}
				lastAtt = att
				if att.Completed && len(att.Chunks) == 0 {
					break
				}
			}

			fields := map[string]any{
				"node":        nodeName,
				"transport":   config.RemoteNodeTransportNodeRPC,
				"handle":      startRes.Handle,
				"status":      lastAtt.Status,
				"command":     cmdName,
				"args":        cmdArgs,
				"exit_code":   lastAtt.ExitCode,
				"stdout":      stdoutBuf.String(),
				"stderr":      stderrBuf.String(),
				"duration_ms": lastAtt.DurationMS,
				"truncated":   lastAtt.Truncated,
			}
			if (lastAtt.ExitCode == 0 && strings.TrimSpace(lastAtt.Error) == "") || allowNonZero {
				return response.OK(ctx, fields)
			}
			errMsg := strings.TrimSpace(lastAtt.Error)
			if errMsg == "" {
				errMsg = fmt.Sprintf("remote node task %q failed with exit code %d", cmdName, lastAtt.ExitCode)
			}
			execErr := errcode.ErrExecutorFailed.WithMsg(errMsg)
			fields["ok"] = false
			fields["code"] = errcode.ErrExecutorFailed.Code
			fields["error"] = execErr.Error()
			_ = response.JSON(ctx, fields)
			code := lastAtt.ExitCode
			if code == 0 {
				code = 1
			}
			return &ExitError{Code: code, Printed: true, Err: execErr}
		},
	}
	cmd.Flags().SetInterspersed(false)
	cmd.Flags().DurationVar(&timeout, "timeout", 30*time.Second, "Command execution timeout")
	cmd.Flags().StringVar(&cwd, "cwd", "", "Working directory (node_rpc remote nodes only)")
	cmd.Flags().BoolVar(&allowNonZero, "allow-nonzero", false, "Return exit 0 and ok=true even if the remote command exits non-zero (still fails on allowlist/transport errors)")
	return cmd
}
