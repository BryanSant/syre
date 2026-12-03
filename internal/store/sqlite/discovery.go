package sqlite

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/store"
)

// IgnoreRepo persists a dismissed discovered repo key (normalized remote URL or path)
// so it will not be re-proposed during workspace discovery.
func (s *SQLiteStore) IgnoreRepo(ctx context.Context, r store.IgnoredRepo) error {
	r.RemoteURL = gitutil.NormalizeRemoteURL(r.RemoteURL)
	r.Path = strings.TrimSpace(r.Path)
	r.Key = strings.TrimSpace(r.Key)
	if r.Key == "" {
		if r.RemoteURL != "" {
			r.Key = r.RemoteURL
		} else {
			r.Key = r.Path
		}
	} else if r.RemoteURL != "" && gitutil.NormalizeRemoteURL(r.Key) == r.RemoteURL {
		r.Key = r.RemoteURL
	}
	if r.Key == "" {
		return fmt.Errorf("%w: ignored repo key is required", store.ErrInvalidWork)
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO ignored_repos (key, remote_url, path, created_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET
			remote_url = CASE WHEN excluded.remote_url != '' THEN excluded.remote_url ELSE ignored_repos.remote_url END,
			path       = CASE WHEN excluded.path != '' THEN excluded.path ELSE ignored_repos.path END
	`, r.Key, r.RemoteURL, r.Path, formatTime(r.CreatedAt))
	return err
}

// UnignoreRepo removes an ignored repo entry by its key (accepting raw or normalized URLs).
func (s *SQLiteStore) UnignoreRepo(ctx context.Context, key string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return fmt.Errorf("%w: ignored repo key is required", store.ErrInvalidWork)
	}
	norm := gitutil.NormalizeRemoteURL(key)
	if norm != "" && norm != key {
		_, err := s.db.ExecContext(ctx, `DELETE FROM ignored_repos WHERE key = ? OR key = ? OR remote_url = ?`, key, norm, norm)
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM ignored_repos WHERE key = ? OR remote_url = ?`, key, key)
	return err
}

// ListIgnoredRepos returns all dismissed discovered repositories, newest first.
func (s *SQLiteStore) ListIgnoredRepos(ctx context.Context) ([]store.IgnoredRepo, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT key, remote_url, path, created_at
		FROM ignored_repos
		ORDER BY created_at DESC, key ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.IgnoredRepo{}
	for rows.Next() {
		var (
			r         store.IgnoredRepo
			createdAt string
		)
		if err := rows.Scan(&r.Key, &r.RemoteURL, &r.Path, &createdAt); err != nil {
			return nil, err
		}
		r.CreatedAt = parseTime(createdAt)
		out = append(out, r)
	}
	return out, rows.Err()
}
