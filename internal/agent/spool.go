package agent

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const (
	spoolMaxRows = 10000
)

type spoolItem struct {
	ID      int64
	Payload string
}

// spool is a bounded, durable local outbox for completed rounds. A result is
// deleted only after the server has processed the sync response.
type spool struct {
	db        *sql.DB
	maxRows   int
	mu        sync.Mutex
	protected map[int64]struct{}
}

func openSpool(stateDir string) (*spool, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("agent: create state_dir: %w", err)
	}
	path := filepath.Join(stateDir, "agent-spool.db")
	u := url.URL{Scheme: "file", Path: path}
	// synchronous(NORMAL) in WAL mode keeps committed transactions durable
	// across process crashes (a power loss may roll back the newest commit,
	// never corrupt the database), while avoiding a full fsync per result.
	dsn := u.String() + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("agent: open spool: %w", err)
	}
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS spool (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			payload TEXT NOT NULL,
			created_at INTEGER NOT NULL
		) STRICT`); err != nil {
		db.Close()
		return nil, fmt.Errorf("agent: migrate spool: %w", err)
	}
	_ = os.Chmod(path, 0o600)
	return &spool{db: db, maxRows: spoolMaxRows, protected: make(map[int64]struct{})}, nil
}

func (s *spool) Close() error { return s.db.Close() }

func (s *spool) add(ctx context.Context, payload string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("agent: begin spool add: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO spool(payload,created_at) VALUES(?,?)`, payload, now.UTC().Unix(),
	); err != nil {
		return fmt.Errorf("agent: insert spool entry: %w", err)
	}
	// Retain only the newest spoolMaxRows entries, but never trim a row that
	// belongs to a batch currently being uploaded. Those ids are protected by
	// pendingProtected until the upload is acknowledged or released.
	var total int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM spool`).Scan(&total); err != nil {
		return fmt.Errorf("agent: count spool for trim: %w", err)
	}
	if excess := total - s.maxRows; excess > 0 {
		query := `DELETE FROM spool WHERE id IN (
			SELECT id FROM spool %s ORDER BY id ASC LIMIT ?
		)`
		args := make([]any, 0, len(s.protected)+1)
		filter := ""
		if len(s.protected) > 0 {
			var b strings.Builder
			b.WriteString("WHERE id NOT IN (")
			first := true
			for id := range s.protected {
				if !first {
					b.WriteString(",")
				}
				first = false
				b.WriteString("?")
				args = append(args, id)
			}
			b.WriteString(")")
			filter = b.String()
		}
		args = append(args, excess)
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(query, filter), args...); err != nil {
			return fmt.Errorf("agent: trim spool: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("agent: commit spool add: %w", err)
	}
	return nil
}

func (s *spool) pending(ctx context.Context, limit int) ([]spoolItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pendingLocked(ctx, limit)
}

// pendingProtected returns the oldest pending rows and marks them as
// in-flight so a concurrent add cannot trim them before their upload is
// acknowledged. Callers must call release when the batch is no longer in
// flight (including on error).
func (s *spool) pendingProtected(ctx context.Context, limit int) ([]spoolItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	items, err := s.pendingLocked(ctx, limit)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		s.protected[item.ID] = struct{}{}
	}
	return items, nil
}

func (s *spool) pendingLocked(ctx context.Context, limit int) ([]spoolItem, error) {
	if limit < 1 || limit > 1000 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, payload FROM spool ORDER BY id ASC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("agent: query spool: %w", err)
	}
	defer rows.Close()
	var out []spoolItem
	for rows.Next() {
		var item spoolItem
		if err := rows.Scan(&item.ID, &item.Payload); err != nil {
			return nil, fmt.Errorf("agent: scan spool: %w", err)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("agent: iterate spool: %w", err)
	}
	return out, nil
}

func (s *spool) remove(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("agent: begin spool remove: %w", err)
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `DELETE FROM spool WHERE id=?`)
	if err != nil {
		return fmt.Errorf("agent: prepare spool delete: %w", err)
	}
	defer stmt.Close()
	for _, id := range ids {
		if _, err := stmt.ExecContext(ctx, id); err != nil {
			return fmt.Errorf("agent: delete spool entry: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("agent: commit spool remove: %w", err)
	}
	return nil
}

func (s *spool) release(ids []int64) {
	if len(ids) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		delete(s.protected, id)
	}
}

func (s *spool) count(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM spool`).Scan(&n); err != nil {
		return 0, fmt.Errorf("agent: count spool: %w", err)
	}
	return n, nil
}
