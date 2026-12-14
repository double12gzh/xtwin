package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

var _ store.ForgeIssueLinkStore = (*Store)(nil)

// UpsertForgeIssueLink persists or updates a Forge issue link (idempotent on (repo_key, idempotency_key) when set).
func (s *Store) UpsertForgeIssueLink(ctx context.Context, link store.ForgeIssueLink) (store.ForgeIssueLink, error) {
	repoKey := strings.TrimSpace(link.RepoKey)
	if repoKey == "" || link.IssueNumber <= 0 {
		return store.ForgeIssueLink{}, errcode.ErrParamMissing.WithMsg("repo_key and positive issue_number are required")
	}
	now := nowRFC3339()
	idemKey := strings.TrimSpace(link.IdempotencyKey)
	if idemKey != "" {
		existing, found, gErr := s.GetForgeIssueLinkByIdempotencyKey(ctx, repoKey, idemKey)
		if gErr != nil {
			return store.ForgeIssueLink{}, gErr
		}
		if found {
			updatedStatus := strings.TrimSpace(link.Status)
			if updatedStatus == "" {
				updatedStatus = existing.Status
			}
			taskID := strings.TrimSpace(link.TaskID)
			if taskID == "" {
				taskID = existing.TaskID
			}
			issueURL := strings.TrimSpace(link.IssueURL)
			if issueURL == "" {
				issueURL = existing.IssueURL
			}
			if _, err := s.db.ExecContext(
				ctx,
				`UPDATE forge_issue_links SET task_id = $1, issue_url = $2, status = $3, updated_at = $4 WHERE id = $5`,
				taskID, issueURL, updatedStatus, now, existing.ID,
			); err != nil {
				return store.ForgeIssueLink{}, errcode.ErrInternal.WithMsg("postgres update forge_issue_link failed").Wrap(err)
			}
			existing.TaskID = taskID
			existing.IssueURL = issueURL
			existing.Status = updatedStatus
			existing.UpdatedAt = now
			return existing, nil
		}
	}

	id := strings.TrimSpace(link.ID)
	if id == "" {
		id = fmt.Sprintf("FIL-%s", uuid.NewString()[:8])
	}
	status := strings.TrimSpace(link.Status)
	if status == "" {
		status = "open"
	}
	createdAt := strings.TrimSpace(link.CreatedAt)
	if createdAt == "" {
		createdAt = now
	}
	if _, err := s.db.ExecContext(
		ctx,
		`INSERT INTO forge_issue_links (
		   id, task_id, repo_key, forge_kind, owner, repo, issue_number, issue_url, idempotency_key, status, created_at, updated_at
		 ) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		id, strings.TrimSpace(link.TaskID), repoKey, strings.TrimSpace(link.ForgeKind),
		strings.TrimSpace(link.Owner), strings.TrimSpace(link.Repo), link.IssueNumber,
		strings.TrimSpace(link.IssueURL), idemKey, status, createdAt, now,
	); err != nil {
		return store.ForgeIssueLink{}, errcode.ErrInternal.WithMsg("postgres insert forge_issue_link failed").Wrap(err)
	}
	link.ID = id
	link.RepoKey = repoKey
	link.IdempotencyKey = idemKey
	link.Status = status
	link.CreatedAt = createdAt
	link.UpdatedAt = now
	return link, nil
}

// GetForgeIssueLinkByIdempotencyKey returns an existing link for (repoKey, idempotencyKey).
func (s *Store) GetForgeIssueLinkByIdempotencyKey(ctx context.Context, repoKey, idempotencyKey string) (store.ForgeIssueLink, bool, error) {
	rk := strings.TrimSpace(repoKey)
	ik := strings.TrimSpace(idempotencyKey)
	if rk == "" || ik == "" {
		return store.ForgeIssueLink{}, false, nil
	}
	var out store.ForgeIssueLink
	err := s.db.QueryRowContext(
		ctx,
		`SELECT id, task_id, repo_key, forge_kind, owner, repo, issue_number, issue_url, idempotency_key, status, created_at, updated_at
		 FROM forge_issue_links WHERE repo_key = $1 AND idempotency_key = $2 LIMIT 1`,
		rk, ik,
	).Scan(
		&out.ID, &out.TaskID, &out.RepoKey, &out.ForgeKind, &out.Owner, &out.Repo,
		&out.IssueNumber, &out.IssueURL, &out.IdempotencyKey, &out.Status, &out.CreatedAt, &out.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return store.ForgeIssueLink{}, false, nil
	}
	if err != nil {
		return store.ForgeIssueLink{}, false, errcode.ErrInternal.WithMsg("postgres get forge_issue_link failed").Wrap(err)
	}
	return out, true, nil
}

// ListForgeIssueLinksByTask returns all Forge issue links associated with taskID.
func (s *Store) ListForgeIssueLinksByTask(ctx context.Context, taskID string) ([]store.ForgeIssueLink, error) {
	tid := strings.TrimSpace(taskID)
	if tid == "" {
		return []store.ForgeIssueLink{}, nil
	}
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT id, task_id, repo_key, forge_kind, owner, repo, issue_number, issue_url, idempotency_key, status, created_at, updated_at
		 FROM forge_issue_links WHERE task_id = $1 ORDER BY created_at ASC`,
		tid,
	)
	if err != nil {
		return nil, errcode.ErrInternal.WithMsg("postgres list forge_issue_links failed").Wrap(err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]store.ForgeIssueLink, 0)
	for rows.Next() {
		var item store.ForgeIssueLink
		if scanErr := rows.Scan(
			&item.ID, &item.TaskID, &item.RepoKey, &item.ForgeKind, &item.Owner, &item.Repo,
			&item.IssueNumber, &item.IssueURL, &item.IdempotencyKey, &item.Status, &item.CreatedAt, &item.UpdatedAt,
		); scanErr != nil {
			return nil, errcode.ErrInternal.WithMsg("postgres scan forge_issue_link failed").Wrap(scanErr)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, errcode.ErrInternal.WithMsg("postgres iterate forge_issue_links failed").Wrap(err)
	}
	return out, nil
}
