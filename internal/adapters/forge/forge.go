// Package forge implements pluggable sdk.Forge adapters for GitHub and GitCode
// plus configurable branch/PR naming convention validators.
package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// KindGitHub identifies the GitHub REST API v3 adapter.
	KindGitHub = "github"
	// KindGitCode identifies the GitCode REST API v5 adapter.
	KindGitCode = "gitcode"

	defaultGitHubTokenEnv  = "GITHUB_TOKEN"  //nolint:gosec // G101: env var name, not a secret value
	defaultGitCodeTokenEnv = "GITCODE_TOKEN" //nolint:gosec // G101: env var name, not a secret value
)

// Client is a pooled REST client implementing sdk.Forge for both GitHub and GitCode.
type Client struct {
	kind       string
	apiBase    string
	webBase    string
	tokenEnv   string
	token      string
	httpClient *http.Client
}

// NewGitHub creates a pooled GitHub REST API v3 sdk.Forge client.
func NewGitHub(token, tokenEnv, apiBase string) *Client {
	if strings.TrimSpace(apiBase) == "" {
		apiBase = "https://api.github.com"
	}
	if strings.TrimSpace(tokenEnv) == "" {
		tokenEnv = defaultGitHubTokenEnv
	}
	return newClient(KindGitHub, apiBase, "https://github.com", tokenEnv, token)
}

// NewGitCode creates a pooled GitCode REST API v5 sdk.Forge client.
func NewGitCode(token, tokenEnv, apiBase string) *Client {
	if strings.TrimSpace(apiBase) == "" {
		apiBase = "https://api.gitcode.com/api/v5"
	}
	if strings.TrimSpace(tokenEnv) == "" {
		tokenEnv = defaultGitCodeTokenEnv
	}
	return newClient(KindGitCode, apiBase, "https://gitcode.com", tokenEnv, token)
}

// ForRepo constructs the matching sdk.Forge adapter from a workspace RepoConfig.
func ForRepo(repo config.RepoConfig) (sdk.Forge, error) {
	kind := strings.ToLower(strings.TrimSpace(repo.Forge))
	if kind == "" {
		kind = KindGitHub
	}
	tokenEnv := strings.TrimSpace(repo.TokenEnv)
	switch kind {
	case KindGitHub:
		if tokenEnv == "" {
			tokenEnv = defaultGitHubTokenEnv
		}
		return NewGitHub(os.Getenv(tokenEnv), tokenEnv, repo.APIBase), nil
	case KindGitCode:
		if tokenEnv == "" {
			tokenEnv = defaultGitCodeTokenEnv
		}
		return NewGitCode(os.Getenv(tokenEnv), tokenEnv, repo.APIBase), nil
	default:
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("unsupported forge %q (expected github or gitcode)", kind))
	}
}

func newClient(kind, apiBase, webBase, tokenEnv, token string) *Client {
	return &Client{
		kind:     kind,
		apiBase:  strings.TrimRight(strings.TrimSpace(apiBase), "/"),
		webBase:  strings.TrimRight(webBase, "/"),
		tokenEnv: tokenEnv,
		token:    strings.TrimSpace(token),
		httpClient: &http.Client{
			Timeout: 20 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        16,
				MaxIdleConnsPerHost: 8,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}
}

// Name returns the forge identifier ("github" or "gitcode").
func (c *Client) Name() string { return c.kind }

// ListPRs lists pull requests for owner/repo filtered by state ("open", "closed", "all").
func (c *Client) ListPRs(ctx context.Context, owner, repo, state string, limit int) ([]sdk.PRSummary, error) {
	if state == "" {
		state = "open"
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls", c.apiBase, owner, repo)
	var rawList []map[string]any
	err := c.doJSON(ctx, http.MethodGet, endpoint, map[string]string{
		"state":    state,
		"per_page": strconv.Itoa(limit),
	}, nil, &rawList)
	if err != nil {
		return nil, err
	}
	out := make([]sdk.PRSummary, 0, len(rawList))
	for _, item := range rawList {
		out = append(out, c.normalizePR(item, owner, repo))
	}
	return out, nil
}

// GetPR fetches a single pull request by number.
func (c *Client) GetPR(ctx context.Context, owner, repo string, number int) (sdk.PRSummary, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d", c.apiBase, owner, repo, number)
	var raw map[string]any
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, nil, &raw); err != nil {
		return sdk.PRSummary{}, err
	}
	return c.normalizePR(raw, owner, repo), nil
}

// CreatePR opens a new pull request.
func (c *Client) CreatePR(ctx context.Context, req sdk.CreatePRRequest) (sdk.PRSummary, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls", c.apiBase, req.Owner, req.Repo)
	payload := map[string]any{
		"title": req.Title,
		"head":  req.Head,
		"base":  req.Base,
		"body":  req.Body,
		"draft": req.Draft,
	}
	var raw map[string]any
	if err := c.doJSON(ctx, http.MethodPost, endpoint, nil, payload, &raw); err != nil {
		return sdk.PRSummary{}, err
	}
	return c.normalizePR(raw, req.Owner, req.Repo), nil
}

// ListComments retrieves comments on a pull request.
func (c *Client) ListComments(ctx context.Context, owner, repo string, number int) ([]sdk.PRComment, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments", c.apiBase, owner, repo, number)
	if c.kind == KindGitCode {
		endpoint = fmt.Sprintf("%s/repos/%s/%s/pulls/%d/comments", c.apiBase, owner, repo, number)
	}
	var rawList []map[string]any
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, nil, &rawList); err != nil {
		return nil, err
	}
	out := make([]sdk.PRComment, 0, len(rawList))
	for _, m := range rawList {
		author := ""
		if u, ok := m["user"].(map[string]any); ok {
			author = firstStr(anyStr(u["login"]), anyStr(u["name"]))
		}
		out = append(out, sdk.PRComment{
			ID:        anyStr(m["id"]),
			Author:    author,
			Body:      anyStr(m["body"]),
			CreatedAt: anyStr(m["created_at"]),
		})
	}
	return out, nil
}

// Health checks token configuration for the forge client without exposing secret values.
func (c *Client) Health(_ context.Context) sdk.HealthReport {
	if c.token == "" {
		return sdk.HealthReport{
			Name:       c.kind,
			Kind:       string(sdk.PluginKindForge),
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("token env %s is not set for %s", c.tokenEnv, c.apiBase),
			ActionHint: fmt.Sprintf("export %s in your workspace .env to enable %s PR operations", c.tokenEnv, c.kind),
		}
	}
	return sdk.HealthReport{
		Name:   c.kind,
		Kind:   string(sdk.PluginKindForge),
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("configured for %s (token env %s present)", c.apiBase, c.tokenEnv),
	}
}

func (c *Client) doJSON(ctx context.Context, method, rawURL string, query map[string]string, body any, out any) error {
	if c.token == "" {
		return errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("%s token missing (env %s)", c.kind, c.tokenEnv)).
			WithHint(fmt.Sprintf("set %s in your workspace .env file", c.tokenEnv))
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return errcode.ErrParamInvalid.Wrap(err)
	}
	if len(query) > 0 {
		q := u.Query()
		for k, v := range query {
			if v != "" {
				q.Set(k, v)
			}
		}
		u.RawQuery = q.Encode()
	}
	var reqBody io.Reader
	if body != nil {
		b, mErr := json.Marshal(body)
		if mErr != nil {
			return errcode.ErrInternal.Wrap(mErr)
		}
		reqBody = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), reqBody)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if c.kind == KindGitHub {
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	if reqID := logger.RequestIDFromContext(ctx); reqID != "" {
		req.Header.Set(logger.RequestIDHeader, reqID)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return errcode.ErrExecutorFailed.WithMsg(logger.RedactSecrets(err.Error())).Wrap(err)
	}
	defer resp.Body.Close()

	rawBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return errcode.ErrExecutorFailed.Wrap(err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := logger.RedactSecrets(strings.TrimSpace(string(rawBytes)))
		if len(snippet) > 240 {
			snippet = snippet[:240] + "..."
		}
		return errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("%s API HTTP %d (%s %s): %s", c.kind, resp.StatusCode, method, u.Path, snippet)).
			WithHint(fmt.Sprintf("verify %s permissions and repository owner/name in config.yaml", c.tokenEnv))
	}
	if out == nil || len(bytes.TrimSpace(rawBytes)) == 0 {
		return nil
	}
	return json.Unmarshal(rawBytes, out)
}

func (c *Client) normalizePR(raw map[string]any, owner, repo string) sdk.PRSummary {
	num := anyInt(raw["number"])
	state := strings.ToLower(anyStr(raw["state"]))
	mergedAt := anyStr(raw["merged_at"])
	merged, _ := raw["merged"].(bool)
	if !merged && (mergedAt != "" || state == "merged") {
		merged = true
	}
	headRef := ""
	if h, ok := raw["head"].(map[string]any); ok {
		headRef = anyStr(h["ref"])
	}
	baseRef := ""
	if b, ok := raw["base"].(map[string]any); ok {
		baseRef = anyStr(b["ref"])
	}
	htmlURL := anyStr(raw["html_url"])
	if htmlURL == "" && num > 0 {
		htmlURL = fmt.Sprintf("%s/%s/%s/pull/%d", c.webBase, owner, repo, num)
	}
	return sdk.PRSummary{
		Forge:     c.kind,
		Owner:     owner,
		Repo:      repo,
		Number:    num,
		Title:     anyStr(raw["title"]),
		State:     state,
		Merged:    merged,
		MergedAt:  mergedAt,
		Head:      headRef,
		Base:      baseRef,
		HTMLURL:   htmlURL,
		UpdatedAt: anyStr(raw["updated_at"]),
	}
}

// ValidateBranchName verifies a branch follows `<prefix>/<type>/<ISSUE-num>-<slug>` when configured.
func ValidateBranchName(branch, branchPrefix, issuePrefix string) error {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return errcode.ErrParamMissing.WithMsg("branch name is empty")
	}
	pfx := strings.Trim(strings.TrimSpace(branchPrefix), "/")
	ipfx := strings.ToUpper(strings.TrimSpace(issuePrefix))
	if pfx == "" {
		pfx = "agent"
	}
	pattern := `^` + regexp.QuoteMeta(pfx) + `/(feat|fix|bug|hotfix|refactor|chore|docs|test|perf)/`
	if ipfx != "" {
		pattern += regexp.QuoteMeta(ipfx) + `-\d+-[a-z0-9][a-z0-9-]*$`
	} else {
		pattern += `[a-z0-9][a-z0-9-]*$`
	}
	if !regexp.MustCompile(pattern).MatchString(branch) {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("branch %q does not match expected pattern %s", branch, pattern))
	}
	return nil
}

func anyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strconv.FormatInt(int64(x), 10)
	default:
		return fmt.Sprintf("%v", x)
	}
}

func anyInt(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case string:
		n, _ := strconv.Atoi(x)
		return n
	default:
		return 0
	}
}

func firstStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
