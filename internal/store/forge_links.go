package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

const forgeIssueLinksMigrationErrMsg = "sqlite forge_issue_links migration failed"

var _ ForgeIssueLinkStore = (*Store)(nil)

func migrateForgeIssueLinksTx(ctx context.Context, tx *sql.Tx) error {
	return execEmbeddedMigrationTx(ctx, tx, migrationForgeIssueLinks, forgeIssueLinksMigrationErrMsg)
}

// UpsertForgeIssueLink persists or updates a Forge issue link (idempotent on (repo_key, idempotency_key) when set).
func (s *Store) UpsertForgeIssueLink(ctx context.Context, link ForgeIssueLink) (ForgeIssueLink, error) {
	repoKey := strings.TrimSpace(link.RepoKey)
	if repoKey == "" || link.IssueNumber <= 0 {
		return ForgeIssueLink{}, errcode.ErrParamMissing.WithMsg("repo_key and positive issue_number are required")
	}
	db, err := s.openDB()
	if err != nil {
		return ForgeIssueLink{}, err
	}
	now := nowRFC3339()
	idemKey := strings.TrimSpace(link.IdempotencyKey)
	if idemKey != "" {
		existing, found, gErr := s.GetForgeIssueLinkByIdempotencyKey(ctx, repoKey, idemKey)
		if gErr != nil {
			return ForgeIssueLink{}, gErr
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
			if _, err := db.ExecContext(
				ctx,
				`UPDATE forge_issue_links SET task_id = ?, issue_url = ?, status = ?, updated_at = ? WHERE id = ?`,
				taskID, issueURL, updatedStatus, now, existing.ID,
			); err != nil {
				return ForgeIssueLink{}, errcode.ErrInternal.WithMsg("update forge_issue_link failed").Wrap(err)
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
	if _, err := db.ExecContext(
		ctx,
		`INSERT INTO forge_issue_links (
		   id, task_id, repo_key, forge_kind, owner, repo, issue_number, issue_url, idempotency_key, status, created_at, updated_at
		 ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, strings.TrimSpace(link.TaskID), repoKey, strings.TrimSpace(link.ForgeKind),
		strings.TrimSpace(link.Owner), strings.TrimSpace(link.Repo), link.IssueNumber,
		strings.TrimSpace(link.IssueURL), idemKey, status, createdAt, now,
	); err != nil {
		return ForgeIssueLink{}, errcode.ErrInternal.WithMsg("insert forge_issue_link failed").Wrap(err)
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
func (s *Store) GetForgeIssueLinkByIdempotencyKey(ctx context.Context, repoKey, idempotencyKey string) (ForgeIssueLink, bool, error) {
	rk := strings.TrimSpace(repoKey)
	ik := strings.TrimSpace(idempotencyKey)
	if rk == "" || ik == "" {
		return ForgeIssueLink{}, false, nil
	}
	db, err := s.openDB()
	if err != nil {
		return ForgeIssueLink{}, false, err
	}
	var out ForgeIssueLink
	err = db.QueryRowContext(
		ctx,
		`SELECT id, task_id, repo_key, forge_kind, owner, repo, issue_number, issue_url, idempotency_key, status, created_at, updated_at
		 FROM forge_issue_links WHERE repo_key = ? AND idempotency_key = ? LIMIT 1`,
		rk, ik,
	).Scan(
		&out.ID, &out.TaskID, &out.RepoKey, &out.ForgeKind, &out.Owner, &out.Repo,
		&out.IssueNumber, &out.IssueURL, &out.IdempotencyKey, &out.Status, &out.CreatedAt, &out.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ForgeIssueLink{}, false, nil
	}
	if err != nil {
		return ForgeIssueLink{}, false, errcode.ErrInternal.WithMsg("get forge_issue_link failed").Wrap(err)
	}
	return out, true, nil
}

// ListForgeIssueLinksByTask returns all Forge issue links associated with taskID.
func (s *Store) ListForgeIssueLinksByTask(ctx context.Context, taskID string) ([]ForgeIssueLink, error) {
	tid := strings.TrimSpace(taskID)
	if tid == "" {
		return []ForgeIssueLink{}, nil
	}
	db, err := s.openDB()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(
		ctx,
		`SELECT id, task_id, repo_key, forge_kind, owner, repo, issue_number, issue_url, idempotency_key, status, created_at, updated_at
		 FROM forge_issue_links WHERE task_id = ? ORDER BY created_at ASC`,
		tid,
	)
	if err != nil {
		return nil, errcode.ErrInternal.WithMsg("list forge_issue_links failed").Wrap(err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]ForgeIssueLink, 0)
	for rows.Next() {
		var item ForgeIssueLink
		if scanErr := rows.Scan(
			&item.ID, &item.TaskID, &item.RepoKey, &item.ForgeKind, &item.Owner, &item.Repo,
			&item.IssueNumber, &item.IssueURL, &item.IdempotencyKey, &item.Status, &item.CreatedAt, &item.UpdatedAt,
		); scanErr != nil {
			return nil, errcode.ErrInternal.WithMsg("scan forge_issue_link failed").Wrap(scanErr)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, errcode.ErrInternal.WithMsg("iterate forge_issue_links failed").Wrap(err)
	}
	return out, nil
}
