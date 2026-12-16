package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/node"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
)

const (
	nodePullChunkSize          = 65536
	nodePullDefaultMaxFiles    = 200
	nodePullDefaultMaxBytes    = 4 << 20
	nodePullManifestFilename   = "manifest.json"
	nodePullMaxPaginationSteps = 256
)

type nodePullFileReport struct {
	Action       string `json:"action"`
	RemoteSHA256 string `json:"remote_sha256"`
	LocalSHA256  string `json:"local_sha256"`
	Bytes        int    `json:"bytes"`
}

type nodePullManifest struct {
	Node      string                        `json:"node"`
	RemoteDir string                        `json:"remote_dir"`
	PulledAt  string                        `json:"pulled_at"`
	Files     map[string]nodePullFileReport `json:"files"`
}

func (a *app) newNodePullCmd() *cobra.Command {
	var (
		includes     []string
		explicitList []string
		writeMan     bool
		dryRun       bool
		maxFiles     int
		maxFileBytes int64
		timeout      time.Duration
	)
	cmd := &cobra.Command{
		Use:   "pull <node> <remote_dir> <local_dir>",
		Short: "Mirror confined files read-only from a node_rpc remote directory into a local directory",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			_, nodeName, rn, err := a.resolveConfiguredRemoteNode(args[0])
			if err != nil {
				return err
			}
			if rn.EffectiveTransport() != config.RemoteNodeTransportNodeRPC {
				return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("node %q uses transport %q; 'xtwin node pull' requires %q", nodeName, rn.EffectiveTransport(), config.RemoteNodeTransportNodeRPC))
			}

			remoteDir := strings.TrimSpace(args[1])
			localDir := strings.TrimSpace(args[2])
			if remoteDir == "" || localDir == "" {
				return errcode.ErrParamMissing.WithMsg("remote_dir and local_dir are required")
			}
			if maxFiles <= 0 {
				maxFiles = nodePullDefaultMaxFiles
			}
			if maxFileBytes <= 0 {
				maxFileBytes = nodePullDefaultMaxBytes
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

			res, err := executeNodePull(callCtx, client, nodePullOptions{
				NodeName:      nodeName,
				RemoteDir:     remoteDir,
				LocalDir:      localDir,
				Includes:      includes,
				ExplicitFiles: explicitList,
				WriteManifest: writeMan,
				DryRun:        dryRun,
				MaxFiles:      maxFiles,
				MaxFileBytes:  maxFileBytes,
			})
			if err != nil {
				return err
			}
			return response.OK(ctx, res)
		},
	}

	cmd.Flags().StringSliceVar(&includes, "include", nil, "Optional glob pattern(s) filtering filenames to pull (e.g. '*.md')")
	cmd.Flags().StringSliceVar(&explicitList, "files", nil, "Optional explicit filename(s) inside remote_dir to pull (missing files reported)")
	cmd.Flags().BoolVar(&writeMan, "manifest", false, "Atomically write manifest.json with per-file SHA-256 checksums into local_dir")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Compare remote and local checksums without modifying local_dir")
	cmd.Flags().IntVar(&maxFiles, "max-files", nodePullDefaultMaxFiles, "Maximum number of files allowed per pull")
	cmd.Flags().Int64Var(&maxFileBytes, "max-file-bytes", nodePullDefaultMaxBytes, "Maximum bytes allowed per mirrored file")
	cmd.Flags().DurationVar(&timeout, "timeout", 60*time.Second, "Overall pull timeout")
	return cmd
}

type nodePullOptions struct {
	NodeName      string
	RemoteDir     string
	LocalDir      string
	Includes      []string
	ExplicitFiles []string
	WriteManifest bool
	DryRun        bool
	MaxFiles      int
	MaxFileBytes  int64
}

func executeNodePull(ctx context.Context, client *node.Client, opts nodePullOptions) (map[string]any, error) {
	entries, err := client.ListDir(ctx, opts.RemoteDir)
	if err != nil {
		return nil, err
	}

	available := make(map[string]bool, len(entries))
	for _, e := range entries {
		if e.IsDir {
			continue
		}
		name := strings.TrimSpace(e.Name)
		if isSafeSingleFilename(name) {
			available[name] = true
		}
	}

	var targetNames []string
	missing := make([]string, 0)
	if len(opts.ExplicitFiles) > 0 {
		for _, raw := range opts.ExplicitFiles {
			name := strings.TrimSpace(raw)
			if !isSafeSingleFilename(name) {
				return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid filename %q in --files", raw))
			}
			if !available[name] {
				missing = append(missing, name)
				continue
			}
			targetNames = append(targetNames, name)
		}
	} else {
		for name := range available {
			if matchAnyGlob(name, opts.Includes) {
				targetNames = append(targetNames, name)
			}
		}
		sort.Strings(targetNames)
	}

	if len(targetNames) > opts.MaxFiles {
		return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("matched %d files, exceeding --max-files (%d)", len(targetNames), opts.MaxFiles))
	}

	cleanLocalDir := filepath.Clean(opts.LocalDir)
	if !opts.DryRun {
		if err := os.MkdirAll(cleanLocalDir, 0o750); err != nil {
			return nil, errcode.ErrInternal.WithMsg(fmt.Sprintf("failed creating local_dir %q: %v", cleanLocalDir, err))
		}
	}

	filesReport := make(map[string]nodePullFileReport, len(targetNames))
	written := 0
	unchanged := 0

	for _, name := range targetNames {
		remoteFilePath := path.Join(opts.RemoteDir, name)
		content, rErr := readFullRemoteNodeFile(ctx, client, remoteFilePath, opts.MaxFileBytes)
		if rErr != nil {
			return nil, rErr
		}
		remoteSHA := sha256HexBytes(content)
		localPath := filepath.Join(cleanLocalDir, name)
		existingBytes, readErr := os.ReadFile(localPath) // #nosec G304 -- single-segment filename verified by isSafeSingleFilename
		localSHA := ""
		if readErr == nil {
			localSHA = sha256HexBytes(existingBytes)
		}

		action := "unchanged"
		if localSHA != remoteSHA {
			if opts.DryRun {
				action = "would_update"
			} else {
				if err := atomicWriteBytes(localPath, content, 0o644); err != nil {
					return nil, errcode.ErrInternal.WithMsg(fmt.Sprintf("failed writing %q: %v", localPath, err))
				}
				localSHA = remoteSHA
				action = "updated"
				written++
			}
		} else {
			unchanged++
		}

		filesReport[name] = nodePullFileReport{
			Action:       action,
			RemoteSHA256: remoteSHA,
			LocalSHA256:  localSHA,
			Bytes:        len(content),
		}
	}

	manifestPath := ""
	if opts.WriteManifest {
		man := nodePullManifest{
			Node:      opts.NodeName,
			RemoteDir: opts.RemoteDir,
			PulledAt:  time.Now().UTC().Format(time.RFC3339),
			Files:     filesReport,
		}
		manBytes, mErr := json.MarshalIndent(man, "", "  ")
		if mErr != nil {
			return nil, errcode.ErrInternal.Wrap(mErr)
		}
		manBytes = append(manBytes, '\n')
		manifestPath = filepath.Join(cleanLocalDir, nodePullManifestFilename)
		if !opts.DryRun {
			if err := atomicWriteBytes(manifestPath, manBytes, 0o644); err != nil {
				return nil, errcode.ErrInternal.WithMsg(fmt.Sprintf("failed writing manifest %q: %v", manifestPath, err))
			}
		}
	}

	res := map[string]any{
		"node":          opts.NodeName,
		"remote_dir":    opts.RemoteDir,
		"local_dir":     cleanLocalDir,
		"dry_run":       opts.DryRun,
		"matched_count": len(targetNames),
		"written":       written,
		"unchanged":     unchanged,
		"missing_files": missing,
		"files":         filesReport,
	}
	if manifestPath != "" {
		res["manifest_path"] = manifestPath
	}
	return res, nil
}

func readFullRemoteNodeFile(ctx context.Context, client *node.Client, remotePath string, maxFileBytes int64) ([]byte, error) {
	var buf bytes.Buffer
	var offset int64
	for step := 0; step < nodePullMaxPaginationSteps; step++ {
		res, err := client.ReadFile(ctx, remotePath, offset, nodePullChunkSize)
		if err != nil {
			return nil, err
		}
		if res.Content != "" {
			if int64(buf.Len()+len(res.Content)) > maxFileBytes {
				return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("remote file %q exceeds --max-file-bytes (%d)", remotePath, maxFileBytes))
			}
			buf.WriteString(res.Content)
		}
		if res.EOF || res.BytesRead <= 0 {
			return buf.Bytes(), nil
		}
		offset += int64(res.BytesRead)
	}
	return nil, errcode.ErrInternal.WithMsg(fmt.Sprintf("exceeded pagination limit reading %q", remotePath))
}

func isSafeSingleFilename(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) {
		return false
	}
	return filepath.Base(name) == name
}

func matchAnyGlob(name string, patterns []string) bool {
	if len(patterns) == 0 {
		return true
	}
	for _, pat := range patterns {
		trimmed := strings.TrimSpace(pat)
		if trimmed == "" {
			continue
		}
		if matched, err := filepath.Match(trimmed, name); err == nil && matched {
			return true
		}
	}
	return false
}

func atomicWriteBytes(dest string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(dest)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Chmod(tmpPath, perm); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		cleanup()
		return err
	}
	return nil
}
