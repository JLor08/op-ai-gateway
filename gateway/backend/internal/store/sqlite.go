// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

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

	// modernc.org/sqlite registers the "sqlite" database/sql driver.
	_ "modernc.org/sqlite"
)

type SQLStore struct {
	db             *sql.DB
	dl             dialect
	usageErrMu     sync.RWMutex
	lastUsageError error
}

// SQLiteStore is retained as an alias so existing references keep compiling.
type SQLiteStore = SQLStore

func OpenSQLite(path string) (*SQLStore, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, fmt.Errorf("sqlite path is required")
	}
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve sqlite path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(absolutePath), 0o755); err != nil {
		return nil, fmt.Errorf("create sqlite directory: %w", err)
	}
	db, err := sql.Open("sqlite", sqliteDSN(absolutePath))
	if err != nil {
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite database: %w", err)
	}
	return &SQLStore{db: db, dl: sqliteDialect{}}, nil
}

func sqliteDSN(path string) string {
	u := url.URL{Scheme: "file", Path: path}
	q := u.Query()
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "busy_timeout(5000)")
	u.RawQuery = q.Encode()
	return u.String()
}

func (s *SQLiteStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *SQLStore) exec(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return s.execOn(ctx, s.db, q, args...)
}

// execer is the one method of *sql.DB and *sql.Tx a write helper needs, so the
// same statement text and error mapping can serve both the standalone write
// (the pool) and the same write inside a transaction (the *sql.Tx).
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// execOn is exec against an explicit execer: the pool, or an open transaction
// when several writes must commit or roll back together.
func (s *SQLStore) execOn(ctx context.Context, ex execer, q string, args ...any) (sql.Result, error) {
	return ex.ExecContext(ctx, s.dl.rebind(q), sanitizeArgs(args)...)
}

func (s *SQLStore) query(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	return s.db.QueryContext(ctx, s.dl.rebind(q), sanitizeArgs(args)...)
}

func (s *SQLStore) queryRow(ctx context.Context, q string, args ...any) *sql.Row {
	return s.db.QueryRowContext(ctx, s.dl.rebind(q), sanitizeArgs(args)...)
}

// sanitizeArgs converts the argument types the two drivers bind differently,
// once at this single seam, so every call site can pass native Go values:
//
//   - A bool becomes an int64 0/1. Every boolean flag in this store's schema
//     (chat_log_communication, chat_secret, log_communication, secret,
//     always_reachable, stream, ...) is a plain integer column on BOTH
//     dialects — there is no SQL BOOLEAN type in play. modernc.org/sqlite
//     silently coerces a Go bool into an integer column, but pgx's stdlib
//     driver does not ("unable to encode false into binary format for int4:
//     cannot find encode plan") — a real dialect bug the conformance suite
//     caught (every write of a bool DTO field failed against real Postgres).
//   - A time.Time (or a non-nil *time.Time) becomes the same instant in UTC.
//     modernc.org/sqlite binds a time.Time as its String() text, which keeps
//     the value's zone and any monotonic-clock "m=±…" suffix, and SQLite
//     compares that text with the stored UTC text character by character. A
//     bound in another zone therefore selects the wrong rows (a "created_at
//     >= ?" bound at 14:15 +0100 reads as later than a row at 13:30 UTC).
//     Postgres compares timestamptz by instant, so UTC changes nothing there.
func sanitizeArgs(args []any) []any {
	out := args
	copied := false
	set := func(i int, v any) {
		if !copied {
			// copy-on-write: never mutate the caller's backing array.
			out = append([]any(nil), args...)
			copied = true
		}
		out[i] = v
	}
	for i, a := range args {
		switch v := a.(type) {
		case bool:
			if v {
				set(i, int64(1))
			} else {
				set(i, int64(0))
			}
		case time.Time:
			set(i, v.UTC())
		case *time.Time:
			if v != nil {
				set(i, v.UTC())
			}
		}
	}
	return out
}
