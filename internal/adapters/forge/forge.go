// Package forge implements pluggable sdk.Forge and sdk.IssueForge adapters for
// GitHub, GitCode, and GitLab plus multi-base branch policy, same-origin credential
// guards, commit/MR trailers, and quick-action sanitization.
package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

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
	// KindGitLab identifies the GitLab REST API v4 adapter.
	KindGitLab = "gitlab"

	defaultGitHubTokenEnv  = "GITHUB_TOKEN"  //nolint:gosec // G101: env var name, not a secret value
	defaultGitCodeTokenEnv = "GITCODE_TOKEN" //nolint:gosec // G101: env var name, not a secret value
	defaultGitLabTokenEnv  = "GITLAB_TOKEN"  //nolint:gosec // G101: env var name, not a secret value

	defaultGitLabAPIBase = "https://gitlab.com/api/v4"
	defaultGitLabWebBase = "https://gitlab.com"
	gitLabMRSegment      = "merge_requests"

	stateOpen   = "open"
	stateOpened = "opened"
	stateClosed = "closed"
	stateMerged = "merged"

	prStatusCreated            = "created"
	prStatusReused             = "reused"
	prStatusCredentialsMissing = "credentials_missing"

	redactedMask = "***"
)

var (
	_ sdk.Forge             = (*Client)(nil)
	_ sdk.IssueForge        = (*Client)(nil)
	_ sdk.IssueTrackerForge = (*Client)(nil)
)

//nolint:gosec // G101: regex pattern for secret redaction, not a hardcoded credential
var forgeSecretPattern = regexp.MustCompile(`(?:glpat-[A-Za-z0-9_-]+|gh[po]_[A-Za-z0-9_]+|github_pat_[A-Za-z0-9_]+)`)

type forgeHTTPError struct {
	statusCode int
	err        error
}

func (e *forgeHTTPError) Error() string { return e.err.Error() }
func (e *forgeHTTPError) Unwrap() error { return e.err }

// Client is a pooled REST client implementing sdk.Forge and sdk.IssueForge for GitHub, GitCode, and GitLab.
type Client struct {
	kind              string
	apiBase           string
	webBase           string
	tokenEnv          string
	token             string
	blockQuickActions bool
	coAuthor          string
	coWorkTreeIn      string
	httpClient        *http.Client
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

// NewGitLab creates a pooled GitLab REST API v4 sdk.Forge client.
func NewGitLab(token, tokenEnv, apiBase string) *Client {
	trimmedBase := strings.TrimRight(strings.TrimSpace(apiBase), "/")
	if trimmedBase == "" {
		trimmedBase = defaultGitLabAPIBase
	}
	const apiV4Suffix = "/api/v4"
	var webBase string
	if strings.HasSuffix(strings.ToLower(trimmedBase), apiV4Suffix) {
		webBase = trimmedBase[:len(trimmedBase)-len(apiV4Suffix)]
	} else {
		webBase = trimmedBase
		trimmedBase += apiV4Suffix
	}
	if webBase == "" {
		webBase = defaultGitLabWebBase
	}
	if strings.TrimSpace(tokenEnv) == "" {
		tokenEnv = defaultGitLabTokenEnv
	}
	return newClient(KindGitLab, trimmedBase, webBase, tokenEnv, token)
}

// ForRepo constructs the matching sdk.Forge adapter from a workspace RepoConfig.
func ForRepo(repo config.RepoConfig) (sdk.Forge, error) {
	kind := strings.ToLower(strings.TrimSpace(repo.Forge))
	if kind == "" {
		kind = KindGitHub
	}
	tokenEnv := strings.TrimSpace(repo.TokenEnv)
	var client *Client
	switch kind {
	case KindGitHub:
		if tokenEnv == "" {
			tokenEnv = defaultGitHubTokenEnv
		}
		client = NewGitHub(os.Getenv(tokenEnv), tokenEnv, repo.APIBase)
	case KindGitCode:
		if tokenEnv == "" {
			tokenEnv = defaultGitCodeTokenEnv
		}
		client = NewGitCode(os.Getenv(tokenEnv), tokenEnv, repo.APIBase)
	case KindGitLab:
		if tokenEnv == "" {
			tokenEnv = defaultGitLabTokenEnv
		}
		client = NewGitLab(os.Getenv(tokenEnv), tokenEnv, repo.APIBase)
	default:
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("unsupported forge %q (expected github, gitcode, or gitlab)", kind))
	}
	client.SetBlockQuickActions(repo.ShouldBlockQuickActions())
	client.SetTrailers(repo.CoAuthoredBy, repo.CoWorkTreeIn)
	return client, nil
}

func newClient(kind, apiBase, webBase, tokenEnv, token string) *Client {
	return &Client{
		kind:              kind,
		apiBase:           strings.TrimRight(strings.TrimSpace(apiBase), "/"),
		webBase:           strings.TrimRight(webBase, "/"),
		tokenEnv:          tokenEnv,
		token:             strings.TrimSpace(token),
		blockQuickActions: true,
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

// SetBlockQuickActions toggles pre-write slash quick-action sanitization on CreatePR and issue notes.
func (c *Client) SetBlockQuickActions(block bool) {
	c.blockQuickActions = block
}

// SetTrailers configures default Co-Authored-By and Co-WorkTree-In trailers appended to created PR/MR descriptions.
func (c *Client) SetTrailers(coAuthor, coWorkTreeIn string) {
	c.coAuthor = NormalizeCoAuthorTrailer(coAuthor)
	c.coWorkTreeIn = NormalizeCoWorkTreeInTrailer(coWorkTreeIn)
}

// Name returns the forge identifier ("github", "gitcode", or "gitlab").
func (c *Client) Name() string { return c.kind }

// PrefilledCreatePRURL returns a 1-click browser URL for creating a PR/MR when no token is configured.
func (c *Client) PrefilledCreatePRURL(req sdk.CreatePRRequest) string {
	return BuildPrefilledCreateMRURL(c.kind, c.webBase, req.Owner, req.Repo, req.Head, req.Base, req.Title, req.Draft)
}

// ListPRs lists pull/merge requests for owner/repo filtered by state ("open", "opened", "closed", "merged", "all").
func (c *Client) ListPRs(ctx context.Context, owner, repo, state string, limit int) ([]sdk.PRSummary, error) {
	return c.listPRsWithQuery(ctx, owner, repo, state, limit, nil)
}

func (c *Client) listPRsWithQuery(ctx context.Context, owner, repo, state string, limit int, extraQuery map[string]string) ([]sdk.PRSummary, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	var (
		endpoint string
		query    map[string]string
	)
	if c.kind == KindGitLab {
		glState := strings.ToLower(strings.TrimSpace(state))
		if glState == "" || glState == stateOpen {
			glState = stateOpened
		}
		endpoint = c.gitLabProjectURL(owner, repo, gitLabMRSegment)
		query = map[string]string{
			"state":    glState,
			"per_page": strconv.Itoa(limit),
		}
	} else {
		if state == "" {
			state = stateOpen
		}
		endpoint = fmt.Sprintf("%s/repos/%s/%s/pulls", c.apiBase, owner, repo)
		query = map[string]string{
			"state":    state,
			"per_page": strconv.Itoa(limit),
		}
	}
	for k, v := range extraQuery {
		if v != "" {
			query[k] = v
		}
	}
	var rawList []map[string]any
	err := c.doJSON(ctx, http.MethodGet, endpoint, query, nil, &rawList)
	if err != nil {
		return nil, err
	}
	out := make([]sdk.PRSummary, 0, len(rawList))
	for _, item := range rawList {
		out = append(out, c.normalizePR(item, owner, repo))
	}
	return out, nil
}

// GetPR fetches a single pull/merge request by number (or GitLab iid).
func (c *Client) GetPR(ctx context.Context, owner, repo string, number int) (sdk.PRSummary, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d", c.apiBase, owner, repo, number)
	if c.kind == KindGitLab {
		endpoint = c.gitLabProjectURL(owner, repo, fmt.Sprintf("%s/%d", gitLabMRSegment, number))
	}
	var raw map[string]any
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, nil, &raw); err != nil {
		return sdk.PRSummary{}, err
	}
	return c.normalizePR(raw, owner, repo), nil
}

// GetPRByURL fetches an external PR/MR URL after enforcing strict same-origin validation
// against this client's configured Forge origin before attaching credentials.
func (c *Client) GetPRByURL(ctx context.Context, mrURL string) (sdk.PRSummary, error) {
	if err := ValidateSameOrigin(mrURL, c.apiBase); err != nil {
		return sdk.PRSummary{}, err
	}
	parsed, err := ParseForgeMRURL(mrURL)
	if err != nil {
		return sdk.PRSummary{}, err
	}
	return c.GetPR(ctx, parsed.Owner, parsed.Repo, parsed.Number)
}

// CreatePR opens a new pull/merge request, sanitizing dangerous slash quick actions,
// appending configured trailers, and recovering idempotently if an open PR/MR for the
// same (head, base) already exists on 409/422 conflict responses.
func (c *Client) CreatePR(ctx context.Context, req sdk.CreatePRRequest) (sdk.PRSummary, error) {
	pr, _, err := c.createPRInternal(ctx, req)
	return pr, err
}

// CreateOrReusePR idempotently reuses an existing open or draft PR/MR for the same
// (head, base) before creating a new one, and falls back to a 1-click prefilled URL
// when no Forge auth token is configured.
func (c *Client) CreateOrReusePR(ctx context.Context, req sdk.CreatePRRequest) (sdk.PRCreateResult, error) {
	if c.token == "" {
		prefilled := c.PrefilledCreatePRURL(req)
		return sdk.PRCreateResult{
			PR: sdk.PRSummary{
				Forge:   c.kind,
				Owner:   req.Owner,
				Repo:    req.Repo,
				Title:   req.Title,
				Head:    req.Head,
				Base:    req.Base,
				HTMLURL: prefilled,
			},
			Status:             prStatusCredentialsMissing,
			CredentialsMissing: true,
			PrefilledURL:       prefilled,
		}, nil
	}
	if strings.TrimSpace(req.Head) != "" && strings.TrimSpace(req.Base) != "" {
		existing, found, err := c.findOpenPR(ctx, req.Owner, req.Repo, req.Head, req.Base)
		if err != nil {
			return sdk.PRCreateResult{}, err
		}
		if found {
			return sdk.PRCreateResult{
				PR:     existing,
				Status: prStatusReused,
				Reused: true,
			}, nil
		}
	}
	pr, reused, err := c.createPRInternal(ctx, req)
	if err != nil {
		return sdk.PRCreateResult{}, err
	}
	status := prStatusCreated
	if reused {
		status = prStatusReused
	}
	return sdk.PRCreateResult{
		PR:     pr,
		Status: status,
		Reused: reused,
	}, nil
}

func (c *Client) createPRInternal(ctx context.Context, req sdk.CreatePRRequest) (sdk.PRSummary, bool, error) {
	if c.token == "" {
		prefilled := c.PrefilledCreatePRURL(req)
		hint := fmt.Sprintf("set %s in your workspace .env file", c.tokenEnv)
		if prefilled != "" {
			hint += "; 1-click create URL: " + prefilled
		}
		return sdk.PRSummary{}, false, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("%s token missing (env %s)", c.kind, c.tokenEnv)).
			WithHint(hint)
	}

	body := c.preparePRBody(ctx, req)
	var (
		endpoint string
		payload  map[string]any
	)
	if c.kind == KindGitLab {
		endpoint = c.gitLabProjectURL(req.Owner, req.Repo, gitLabMRSegment)
		payload = map[string]any{
			"title":         req.Title,
			"source_branch": req.Head,
			"target_branch": req.Base,
			"description":   body,
			"draft":         req.Draft || hasDraftPrefix(req.Title),
		}
	} else {
		endpoint = fmt.Sprintf("%s/repos/%s/%s/pulls", c.apiBase, req.Owner, req.Repo)
		payload = map[string]any{
			"title": req.Title,
			"head":  req.Head,
			"base":  req.Base,
			"body":  body,
			"draft": req.Draft,
		}
	}
	var raw map[string]any
	if err := c.doJSON(ctx, http.MethodPost, endpoint, nil, payload, &raw); err != nil {
		var httpErr *forgeHTTPError
		if errors.As(err, &httpErr) &&
			(httpErr.statusCode == http.StatusConflict || httpErr.statusCode == http.StatusUnprocessableEntity) &&
			strings.TrimSpace(req.Head) != "" && strings.TrimSpace(req.Base) != "" {
			if existing, found, fErr := c.findOpenPR(ctx, req.Owner, req.Repo, req.Head, req.Base); fErr == nil && found {
				return existing, true, nil
			}
		}
		return sdk.PRSummary{}, false, err
	}
	return c.normalizePR(raw, req.Owner, req.Repo), false, nil
}

func (c *Client) preparePRBody(ctx context.Context, req sdk.CreatePRRequest) string {
	body := req.Body
	if c.blockQuickActions && body != "" {
		sanitized, blocked := SanitizeForgeMarkdown(body)
		if len(blocked) > 0 {
			logger.Warn(ctx, "sanitized quick actions in forge pull request body", zap.Strings("commands", blocked))
		}
		body = sanitized
	}
	coAuthor := firstNonEmpty(NormalizeCoAuthorTrailer(req.CoAuthoredBy), c.coAuthor)
	coWorkTreeIn := firstNonEmpty(NormalizeCoWorkTreeInTrailer(req.CoWorkTreeIn), c.coWorkTreeIn)
	if coAuthor != "" || coWorkTreeIn != "" {
		body = appendMissingTrailers(body, coWorkTreeIn, coAuthor)
	}
	return body
}

func (c *Client) findOpenPR(ctx context.Context, owner, repo, head, base string) (sdk.PRSummary, bool, error) {
	extra := map[string]string{}
	if c.kind == KindGitLab {
		extra["source_branch"] = head
		extra["target_branch"] = base
	} else {
		extra["base"] = base
	}
	prs, err := c.listPRsWithQuery(ctx, owner, repo, stateOpen, 50, extra)
	if err != nil {
		return sdk.PRSummary{}, false, err
	}
	for _, pr := range prs {
		if pr.Merged {
			continue
		}
		if pr.State != "" && pr.State != stateOpen && pr.State != stateOpened {
			continue
		}
		if strings.TrimSpace(pr.Head) == strings.TrimSpace(head) &&
			strings.TrimSpace(pr.Base) == strings.TrimSpace(base) {
			return pr, true, nil
		}
	}
	return sdk.PRSummary{}, false, nil
}

// ListComments retrieves comments/notes on a pull/merge request.
func (c *Client) ListComments(ctx context.Context, owner, repo string, number int) ([]sdk.PRComment, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments", c.apiBase, owner, repo, number)
	switch c.kind {
	case KindGitCode:
		endpoint = fmt.Sprintf("%s/repos/%s/%s/pulls/%d/comments", c.apiBase, owner, repo, number)
	case KindGitLab:
		endpoint = c.gitLabProjectURL(owner, repo, fmt.Sprintf("%s/%d/notes", gitLabMRSegment, number))
	}
	var rawList []map[string]any
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, nil, &rawList); err != nil {
		return nil, err
	}
	out := make([]sdk.PRComment, 0, len(rawList))
	for _, m := range rawList {
		author := ""
		if u, ok := m["user"].(map[string]any); ok {
			author = firstStr(anyStr(u["login"]), anyStr(u["username"]), anyStr(u["name"]))
		} else if a, ok := m["author"].(map[string]any); ok {
			author = firstStr(anyStr(a["username"]), anyStr(a["login"]), anyStr(a["name"]))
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

// ListIssues lists repository issues across GitHub, GitCode, and GitLab, excluding Pull Requests.
func (c *Client) ListIssues(ctx context.Context, owner, repo, state string, limit int) ([]sdk.IssueSummary, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	normState := strings.ToLower(strings.TrimSpace(state))
	if normState == "" {
		normState = stateOpen
	}
	var endpoint string
	query := map[string]string{
		"per_page": strconv.Itoa(limit),
	}
	if c.kind == KindGitLab {
		endpoint = c.gitLabProjectURL(owner, repo, "issues")
		switch normState {
		case stateOpen, stateOpened:
			query["state"] = stateOpened
		case stateClosed:
			query["state"] = stateClosed
		default:
			query["state"] = "all"
		}
	} else {
		endpoint = fmt.Sprintf("%s/repos/%s/%s/issues", c.apiBase, owner, repo)
		if normState == stateOpened {
			normState = stateOpen
		}
		query["state"] = normState
	}

	var raw []map[string]any
	if err := c.doJSON(ctx, http.MethodGet, endpoint, query, nil, &raw); err != nil {
		return nil, err
	}
	out := make([]sdk.IssueSummary, 0, len(raw))
	for _, item := range raw {
		// GitHub returns Pull Requests in /issues; filter them out unless absent.
		if c.kind != KindGitLab && item["pull_request"] != nil {
			continue
		}
		out = append(out, c.normalizeIssue(item, owner, repo))
	}
	return out, nil
}

// CreateIssue opens a new issue on the repository Forge after sanitizing quick-action directives.
func (c *Client) CreateIssue(ctx context.Context, req sdk.CreateIssueRequest) (sdk.IssueSummary, error) {
	title := strings.TrimSpace(req.Title)
	if title == "" {
		return sdk.IssueSummary{}, errcode.ErrParamMissing.WithMsg("issue title is required")
	}
	desc := strings.TrimSpace(req.Description)
	if c.blockQuickActions && desc != "" {
		sanitized, blocked := SanitizeForgeMarkdown(desc)
		if len(blocked) > 0 {
			logger.Warn(ctx, "sanitized quick actions in forge issue description", zap.Strings("commands", blocked))
		}
		desc = sanitized
	}
	if ik := strings.TrimSpace(req.IdempotencyKey); ik != "" {
		marker := issueIdempotencyMarker(ik)
		if !strings.Contains(desc, marker) {
			if desc != "" {
				desc += "\n\n"
			}
			desc += marker
		}
	}

	var (
		endpoint string
		payload  map[string]any
	)
	if c.kind == KindGitLab {
		endpoint = c.gitLabProjectURL(req.Owner, req.Repo, "issues")
		payload = map[string]any{
			"title":       title,
			"description": desc,
		}
		if len(req.Labels) > 0 {
			payload["labels"] = strings.Join(req.Labels, ",")
		}
	} else {
		endpoint = fmt.Sprintf("%s/repos/%s/%s/issues", c.apiBase, req.Owner, req.Repo)
		payload = map[string]any{
			"title": title,
			"body":  desc,
		}
		if len(req.Labels) > 0 {
			payload["labels"] = req.Labels
		}
	}
	var raw map[string]any
	if err := c.doJSON(ctx, http.MethodPost, endpoint, nil, payload, &raw); err != nil {
		return sdk.IssueSummary{}, err
	}
	return c.normalizeIssue(raw, req.Owner, req.Repo), nil
}

// CreateOrReuseIssue reuses an existing open issue matching idempotency key or exact title
// before creating a new issue on the Forge.
func (c *Client) CreateOrReuseIssue(ctx context.Context, req sdk.CreateIssueRequest) (sdk.IssueCreateResult, error) {
	title := strings.TrimSpace(req.Title)
	if title == "" {
		return sdk.IssueCreateResult{}, errcode.ErrParamMissing.WithMsg("issue title is required")
	}
	openIssues, err := c.ListIssues(ctx, req.Owner, req.Repo, stateOpen, 50)
	if err == nil {
		marker := ""
		if ik := strings.TrimSpace(req.IdempotencyKey); ik != "" {
			marker = issueIdempotencyMarker(ik)
		}
		for _, iss := range openIssues {
			if marker != "" && strings.Contains(iss.Description, marker) {
				return sdk.IssueCreateResult{Issue: iss, Status: prStatusReused, Reused: true}, nil
			}
			if strings.EqualFold(strings.TrimSpace(iss.Title), title) {
				return sdk.IssueCreateResult{Issue: iss, Status: prStatusReused, Reused: true}, nil
			}
		}
	}
	created, err := c.CreateIssue(ctx, req)
	if err != nil {
		return sdk.IssueCreateResult{}, err
	}
	return sdk.IssueCreateResult{Issue: created, Status: prStatusCreated, Reused: false}, nil
}

// UpdateIssue updates title, description, labels, or state of an existing Forge issue.
func (c *Client) UpdateIssue(ctx context.Context, req sdk.UpdateIssueRequest) (sdk.IssueSummary, error) {
	if req.Number <= 0 {
		return sdk.IssueSummary{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid issue number %d", req.Number))
	}
	payload := make(map[string]any)
	if t := strings.TrimSpace(req.Title); t != "" {
		payload["title"] = t
	}
	if d := strings.TrimSpace(req.Description); d != "" {
		clean := d
		if c.blockQuickActions {
			sanitized, _ := SanitizeForgeMarkdown(clean)
			clean = sanitized
		}
		if c.kind == KindGitLab {
			payload["description"] = clean
		} else {
			payload["body"] = clean
		}
	}
	if len(req.Labels) > 0 {
		if c.kind == KindGitLab {
			payload["labels"] = strings.Join(req.Labels, ",")
		} else {
			payload["labels"] = req.Labels
		}
	}
	if st := strings.ToLower(strings.TrimSpace(req.State)); st != "" {
		if c.kind == KindGitLab {
			if st == stateClosed {
				payload["state_event"] = "close"
			} else if st == stateOpen || st == stateOpened {
				payload["state_event"] = "reopen"
			}
		} else {
			if st == stateOpened {
				st = stateOpen
			}
			payload["state"] = st
		}
	}
	if len(payload) == 0 {
		return c.GetIssue(ctx, req.Owner, req.Repo, req.Number)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d", c.apiBase, req.Owner, req.Repo, req.Number)
	if c.kind == KindGitLab {
		endpoint = c.gitLabProjectURL(req.Owner, req.Repo, fmt.Sprintf("issues/%d", req.Number))
	}
	var raw map[string]any
	if err := c.doJSON(ctx, http.MethodPatch, endpoint, nil, payload, &raw); err != nil {
		var httpErr *forgeHTTPError
		if c.kind == KindGitLab && errors.As(err, &httpErr) && httpErr.statusCode == http.StatusMethodNotAllowed {
			if putErr := c.doJSON(ctx, http.MethodPut, endpoint, nil, payload, &raw); putErr != nil {
				return sdk.IssueSummary{}, putErr
			}
			return c.normalizeIssue(raw, req.Owner, req.Repo), nil
		}
		return sdk.IssueSummary{}, err
	}
	return c.normalizeIssue(raw, req.Owner, req.Repo), nil
}

// AddIssueComment appends a sanitized comment note to an existing Forge issue.
func (c *Client) AddIssueComment(ctx context.Context, owner, repo string, number int, body string) error {
	if number <= 0 {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid issue number %d", number))
	}
	clean := strings.TrimSpace(body)
	if clean == "" {
		return errcode.ErrParamMissing.WithMsg("issue comment body is required")
	}
	return c.addIssueNote(ctx, owner, repo, number, clean)
}

func issueIdempotencyMarker(key string) string {
	return fmt.Sprintf("<!-- xtwin-idempotency:%s -->", strings.TrimSpace(key))
}

// GetIssue fetches a single Forge issue by owner/repo and numeric ID/IID.
func (c *Client) GetIssue(ctx context.Context, owner, repo string, number int) (sdk.IssueSummary, error) {
	if number <= 0 {
		return sdk.IssueSummary{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid issue number %d", number))
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d", c.apiBase, owner, repo, number)
	if c.kind == KindGitLab {
		endpoint = c.gitLabProjectURL(owner, repo, fmt.Sprintf("issues/%d", number))
	}
	var raw map[string]any
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, nil, &raw); err != nil {
		return sdk.IssueSummary{}, err
	}
	return c.normalizeIssue(raw, owner, repo), nil
}

// LinkIssue posts a non-closing cross-repo `Refs <proj>#<iid>` reference note on a Forge issue.
func (c *Client) LinkIssue(ctx context.Context, req sdk.LinkIssueRequest) error {
	if req.Number <= 0 {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid issue number %d", req.Number))
	}
	var parts []string
	if strings.TrimSpace(req.RefProject) != "" && req.RefNumber > 0 {
		refLine, err := FormatCrossRepoRef(req.RefProject, req.RefNumber)
		if err != nil {
			return err
		}
		parts = append(parts, refLine)
	}
	if u := strings.TrimSpace(req.RefURL); u != "" {
		parts = append(parts, u)
	}
	if note := strings.TrimSpace(req.Note); note != "" {
		parts = append(parts, note)
	}
	body := strings.Join(parts, "\n\n")
	if strings.TrimSpace(body) == "" {
		return errcode.ErrParamMissing.WithMsg("link issue note or cross-repo reference is required")
	}
	return c.addIssueNote(ctx, req.Owner, req.Repo, req.Number, body)
}

// CloseIssue idempotently closes a Forge issue and optionally records an audit note and labels.
func (c *Client) CloseIssue(ctx context.Context, req sdk.CloseIssueRequest) (sdk.IssueSummary, error) {
	if req.Number <= 0 {
		return sdk.IssueSummary{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid issue number %d", req.Number))
	}
	cur, err := c.GetIssue(ctx, req.Owner, req.Repo, req.Number)
	if err != nil {
		return sdk.IssueSummary{}, err
	}
	if strings.EqualFold(cur.State, stateClosed) {
		return cur, nil
	}
	if note := strings.TrimSpace(req.Note); note != "" {
		if err := c.addIssueNote(ctx, req.Owner, req.Repo, req.Number, note); err != nil {
			return sdk.IssueSummary{}, err
		}
	}

	var (
		endpoint string
		payload  map[string]any
	)
	if c.kind == KindGitLab {
		endpoint = c.gitLabProjectURL(req.Owner, req.Repo, fmt.Sprintf("issues/%d", req.Number))
		payload = map[string]any{"state_event": "close"}
		if len(req.AddLabels) > 0 {
			payload["add_labels"] = strings.Join(req.AddLabels, ",")
		}
	} else {
		endpoint = fmt.Sprintf("%s/repos/%s/%s/issues/%d", c.apiBase, req.Owner, req.Repo, req.Number)
		payload = map[string]any{"state": stateClosed}
		if len(req.AddLabels) > 0 {
			payload["labels"] = req.AddLabels
		}
	}
	var raw map[string]any
	if err := c.doJSON(ctx, http.MethodPatch, endpoint, nil, payload, &raw); err != nil {
		// GitLab uses PUT for issue updates on older versions; retry PUT when PATCH is unsupported.
		var httpErr *forgeHTTPError
		if c.kind == KindGitLab && errors.As(err, &httpErr) && httpErr.statusCode == http.StatusMethodNotAllowed {
			if putErr := c.doJSON(ctx, http.MethodPut, endpoint, nil, payload, &raw); putErr != nil {
				return sdk.IssueSummary{}, putErr
			}
			return c.normalizeIssue(raw, req.Owner, req.Repo), nil
		}
		return sdk.IssueSummary{}, err
	}
	return c.normalizeIssue(raw, req.Owner, req.Repo), nil
}

func (c *Client) addIssueNote(ctx context.Context, owner, repo string, number int, body string) error {
	clean := body
	if c.blockQuickActions && clean != "" {
		sanitized, blocked := SanitizeForgeMarkdown(clean)
		if len(blocked) > 0 {
			logger.Warn(ctx, "sanitized quick actions in forge issue note", zap.Strings("commands", blocked))
		}
		clean = sanitized
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments", c.apiBase, owner, repo, number)
	if c.kind == KindGitLab {
		endpoint = c.gitLabProjectURL(owner, repo, fmt.Sprintf("issues/%d/notes", number))
	}
	return c.doJSON(ctx, http.MethodPost, endpoint, nil, map[string]any{"body": clean}, nil)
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
	if originErr := ValidateSameOrigin(u.String(), c.apiBase); originErr != nil {
		return originErr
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
	if c.kind == KindGitLab {
		req.Header.Set("PRIVATE-TOKEN", c.token)
	} else {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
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
		return errcode.ErrExecutorFailed.WithMsg(c.redactErrorText(err.Error())).Wrap(err)
	}
	defer resp.Body.Close()

	rawBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return errcode.ErrExecutorFailed.Wrap(err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := c.redactErrorText(strings.TrimSpace(string(rawBytes)))
		if len(snippet) > 240 {
			snippet = truncateUTF8Bytes(snippet, 240, "...")
		}
		apiErr := errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("%s API HTTP %d (%s %s): %s", c.kind, resp.StatusCode, method, u.Path, snippet)).
			WithHint(fmt.Sprintf("verify %s permissions and repository owner/name in config.yaml", c.tokenEnv))
		return &forgeHTTPError{statusCode: resp.StatusCode, err: apiErr}
	}
	if out == nil || len(bytes.TrimSpace(rawBytes)) == 0 {
		return nil
	}
	return json.Unmarshal(rawBytes, out)
}

func (c *Client) redactErrorText(raw string) string {
	if raw == "" {
		return ""
	}
	out := logger.RedactSecrets(raw)
	if len(c.token) >= 6 {
		out = strings.ReplaceAll(out, c.token, redactedMask)
	}
	return forgeSecretPattern.ReplaceAllString(out, redactedMask)
}

func truncateUTF8Bytes(s string, maxBytes int, suffix string) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	limit := maxBytes
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	prefix := s[:limit]
	for prefix != "" {
		r, size := utf8.DecodeLastRuneInString(prefix)
		if r == utf8.RuneError && size == 1 {
			prefix = prefix[:len(prefix)-1]
			continue
		}
		break
	}
	return prefix + suffix
}

func (c *Client) gitLabProjectURL(owner, repo, suffix string) string {
	proj := url.PathEscape(projectPath(owner, repo))
	if suffix == "" {
		return fmt.Sprintf("%s/projects/%s", c.apiBase, proj)
	}
	return fmt.Sprintf("%s/projects/%s/%s", c.apiBase, proj, strings.TrimLeft(suffix, "/"))
}

func projectPath(owner, repo string) string {
	o := strings.Trim(strings.TrimSpace(owner), "/")
	r := strings.Trim(strings.TrimSpace(repo), "/")
	if o == "" {
		return r
	}
	if r == "" {
		return o
	}
	return o + "/" + r
}

func hasDraftPrefix(title string) bool {
	lower := strings.ToLower(strings.TrimSpace(title))
	return strings.HasPrefix(lower, "draft:") || strings.HasPrefix(lower, "wip:")
}

func (c *Client) normalizePR(raw map[string]any, owner, repo string) sdk.PRSummary {
	num := anyInt(raw["iid"])
	if num == 0 {
		num = anyInt(raw["number"])
	}
	state := strings.ToLower(anyStr(raw["state"]))
	mergedAt := anyStr(raw["merged_at"])
	mergeCommitSHA := strings.TrimSpace(anyStr(raw["merge_commit_sha"]))
	squashCommitSHA := strings.TrimSpace(anyStr(raw["squash_commit_sha"]))
	merged, _ := raw["merged"].(bool)
	if !merged && (mergedAt != "" || state == stateMerged || (state != stateOpened && state != stateOpen && (mergeCommitSHA != "" || squashCommitSHA != ""))) {
		merged = true
	}
	headRef := ""
	if h, ok := raw["head"].(map[string]any); ok {
		headRef = anyStr(h["ref"])
	}
	if headRef == "" {
		headRef = anyStr(raw["source_branch"])
	}
	baseRef := ""
	if b, ok := raw["base"].(map[string]any); ok {
		baseRef = anyStr(b["ref"])
	}
	if baseRef == "" {
		baseRef = anyStr(raw["target_branch"])
	}
	htmlURL := firstStr(anyStr(raw["html_url"]), anyStr(raw["web_url"]))
	if htmlURL == "" && num > 0 {
		if c.kind == KindGitLab {
			htmlURL = fmt.Sprintf("%s/%s/-/merge_requests/%d", c.webBase, projectPath(owner, repo), num)
		} else {
			htmlURL = fmt.Sprintf("%s/%s/%s/pull/%d", c.webBase, owner, repo, num)
		}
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

func (c *Client) normalizeIssue(raw map[string]any, owner, repo string) sdk.IssueSummary {
	num := anyInt(raw["iid"])
	if num == 0 {
		num = anyInt(raw["number"])
	}
	state := strings.ToLower(anyStr(raw["state"]))
	htmlURL := firstStr(anyStr(raw["html_url"]), anyStr(raw["web_url"]))
	if htmlURL == "" && num > 0 {
		if c.kind == KindGitLab {
			htmlURL = fmt.Sprintf("%s/%s/-/issues/%d", c.webBase, projectPath(owner, repo), num)
		} else {
			htmlURL = fmt.Sprintf("%s/%s/%s/issues/%d", c.webBase, owner, repo, num)
		}
	}
	var labels []string
	if rawLabels, ok := raw["labels"].([]any); ok {
		for _, item := range rawLabels {
			switch l := item.(type) {
			case string:
				if s := strings.TrimSpace(l); s != "" {
					labels = append(labels, s)
				}
			case map[string]any:
				if s := strings.TrimSpace(anyStr(l["name"])); s != "" {
					labels = append(labels, s)
				}
			}
		}
	}
	desc := firstStr(anyStr(raw["description"]), anyStr(raw["body"]))
	return sdk.IssueSummary{
		Forge:       c.kind,
		Owner:       owner,
		Repo:        repo,
		Number:      num,
		Title:       anyStr(raw["title"]),
		Description: desc,
		State:       state,
		Labels:      labels,
		HTMLURL:     htmlURL,
		UpdatedAt:   anyStr(raw["updated_at"]),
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
