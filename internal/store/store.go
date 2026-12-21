// Package store persists swap records in SQLite.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver
)

// 1Click execution statuses.
const (
	StatusPendingDeposit    = "PENDING_DEPOSIT"
	StatusKnownDepositTx    = "KNOWN_DEPOSIT_TX"
	StatusIncompleteDeposit = "INCOMPLETE_DEPOSIT"
	StatusProcessing        = "PROCESSING"
	StatusSuccess           = "SUCCESS"
	StatusRefunded          = "REFUNDED"
	StatusFailed            = "FAILED"
)

// ErrNotFound is returned when no swap matches.
var ErrNotFound = errors.New("swap not found")

// Swap is one quote that was issued with a deposit address, and everything
// learned about it since.
type Swap struct {
	ID        string // correlation id
	CreatedAt time.Time
	UpdatedAt time.Time

	OriginAsset string // THORChain notation
	DestAsset   string
	Recipient   string
	RefundTo    string

	DepositAddress     string
	Reference          string // zero-padded, e.g. "00042"
	Memo               string // the swap memo registered under the reference
	RegistrationHash   string
	RegistrationHeight int64
	ReferenceExpiresAt time.Time // when THORChain stops honouring the reference
	Deadline           time.Time // deadline reported to the client

	AmountIn     string // native base units the customer must send
	AmountInThor string // the same amount in THORChain 1e8 units
	AmountOut    string // expected output, native base units
	MinAmountOut string

	QuoteResponse string // the QuoteResponse JSON exactly as returned

	Status          string
	Terminal        bool   // no further monitoring
	DepositTxHash   string // inbound transaction THORChain matched or the client reported
	SubmittedTxHash string // hash reported through /v0/deposit/submit, not yet seen on THORChain
	Details         string // SwapDetails JSON
	LastError       string
}

// Store wraps the database handle.
type Store struct{ db *sql.DB }

const schema = `
CREATE TABLE IF NOT EXISTS swaps (
	id                   TEXT PRIMARY KEY,
	created_at           INTEGER NOT NULL,
	updated_at           INTEGER NOT NULL,
	origin_asset         TEXT NOT NULL,
	dest_asset           TEXT NOT NULL,
	recipient            TEXT NOT NULL,
	refund_to            TEXT NOT NULL,
	deposit_address      TEXT NOT NULL,
	reference            TEXT NOT NULL,
	memo                 TEXT NOT NULL,
	registration_hash    TEXT NOT NULL,
	registration_height  INTEGER NOT NULL,
	reference_expires_at INTEGER NOT NULL,
	deadline             INTEGER NOT NULL,
	amount_in            TEXT NOT NULL,
	amount_in_thor       TEXT NOT NULL,
	amount_out           TEXT NOT NULL,
	min_amount_out       TEXT NOT NULL,
	quote_response       TEXT NOT NULL,
	status               TEXT NOT NULL,
	terminal             INTEGER NOT NULL DEFAULT 0,
	deposit_tx_hash      TEXT NOT NULL DEFAULT '',
	submitted_tx_hash    TEXT NOT NULL DEFAULT '',
	details              TEXT NOT NULL DEFAULT '',
	last_error           TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS swaps_deposit ON swaps (deposit_address, reference);
CREATE INDEX IF NOT EXISTS swaps_active ON swaps (terminal, created_at);
CREATE INDEX IF NOT EXISTS swaps_origin ON swaps (origin_asset, created_at);
CREATE UNIQUE INDEX IF NOT EXISTS swaps_registration ON swaps (registration_hash);
`

const columns = `id, created_at, updated_at, origin_asset, dest_asset, recipient, refund_to,
	deposit_address, reference, memo, registration_hash, registration_height, reference_expires_at, deadline,
	amount_in, amount_in_thor, amount_out, min_amount_out, quote_response,
	status, terminal, deposit_tx_hash, submitted_tx_hash, details, last_error`

// Open opens (and if needed creates) the database at path. Use ":memory:" for tests.
func Open(path string) (*Store, error) {
	dsn := path
	if path != ":memory:" {
		if dir := filepath.Dir(path); dir != "." {
			if err := os.MkdirAll(dir, 0o750); err != nil {
				return nil, fmt.Errorf("creating database directory: %w", err)
			}
		}
		dsn = "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// A single connection keeps writes serialised and makes ":memory:" coherent.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialising schema: %w", err)
	}
	return &Store{db: db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Ping checks the database is usable.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

func unix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func fromUnix(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.Unix(v, 0).UTC()
}

// Insert stores a new swap.
func (s *Store) Insert(ctx context.Context, w *Swap) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO swaps (`+columns+`) VALUES (`+strings.TrimSuffix(strings.Repeat("?,", 25), ",")+`)`,
		w.ID, unix(w.CreatedAt), unix(w.UpdatedAt), w.OriginAsset, w.DestAsset, w.Recipient, w.RefundTo,
		w.DepositAddress, w.Reference, w.Memo, w.RegistrationHash, w.RegistrationHeight, unix(w.ReferenceExpiresAt), unix(w.Deadline),
		w.AmountIn, w.AmountInThor, w.AmountOut, w.MinAmountOut, w.QuoteResponse,
		w.Status, w.Terminal, w.DepositTxHash, w.SubmittedTxHash, w.Details, w.LastError)
	return err
}

// UpdateProgress saves the fields the monitor changes.
func (s *Store) UpdateProgress(ctx context.Context, w *Swap) error {
	_, err := s.db.ExecContext(ctx, `UPDATE swaps SET updated_at=?, status=?, terminal=?, deposit_tx_hash=?,
		submitted_tx_hash=?, details=?, last_error=? WHERE id=?`,
		unix(w.UpdatedAt), w.Status, w.Terminal, w.DepositTxHash, w.SubmittedTxHash, w.Details, w.LastError, w.ID)
	return err
}

type scanner interface{ Scan(dest ...any) error }

func scan(row scanner) (*Swap, error) {
	var w Swap
	var created, updated, refExp, deadline int64
	err := row.Scan(&w.ID, &created, &updated, &w.OriginAsset, &w.DestAsset, &w.Recipient, &w.RefundTo,
		&w.DepositAddress, &w.Reference, &w.Memo, &w.RegistrationHash, &w.RegistrationHeight, &refExp, &deadline,
		&w.AmountIn, &w.AmountInThor, &w.AmountOut, &w.MinAmountOut, &w.QuoteResponse,
		&w.Status, &w.Terminal, &w.DepositTxHash, &w.SubmittedTxHash, &w.Details, &w.LastError)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	w.CreatedAt, w.UpdatedAt, w.ReferenceExpiresAt, w.Deadline = fromUnix(created), fromUnix(updated), fromUnix(refExp), fromUnix(deadline)
	return &w, nil
}

func (s *Store) query(ctx context.Context, where string, args ...any) ([]*Swap, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+columns+` FROM swaps `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Swap
	for rows.Next() {
		w, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// Get returns a swap by correlation id.
func (s *Store) Get(ctx context.Context, id string) (*Swap, error) {
	return scan(s.db.QueryRowContext(ctx, `SELECT `+columns+` FROM swaps WHERE id=?`, id))
}

// ByDeposit returns the swaps issued for a deposit address, newest first. A
// non-empty reference narrows the result to that reference. Vault addresses
// are shared between quotes, so an address alone can match many swaps.
func (s *Store) ByDeposit(ctx context.Context, address, reference string, limit int) ([]*Swap, error) {
	if reference != "" {
		return s.query(ctx, `WHERE deposit_address=? COLLATE NOCASE AND reference=? ORDER BY created_at DESC, rowid DESC LIMIT ?`, address, reference, limit)
	}
	return s.query(ctx, `WHERE deposit_address=? COLLATE NOCASE ORDER BY created_at DESC, rowid DESC LIMIT ?`, address, limit)
}

// ByTxHash returns the swap an inbound transaction hash is attached to.
func (s *Store) ByTxHash(ctx context.Context, hash string) (*Swap, error) {
	list, err := s.query(ctx, `WHERE deposit_tx_hash=? OR submitted_tx_hash=? ORDER BY created_at DESC LIMIT 1`, hash, hash)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, ErrNotFound
	}
	return list[0], nil
}

// Active returns every swap that still needs monitoring, oldest first.
func (s *Store) Active(ctx context.Context) ([]*Swap, error) {
	return s.query(ctx, `WHERE terminal=0 ORDER BY created_at ASC, rowid ASC`)
}

// LastReference returns the most recently registered reference for an asset
// and when it was registered, to predict the next one.
func (s *Store) LastReference(ctx context.Context, asset string) (reference string, at time.Time, err error) {
	var created int64
	err = s.db.QueryRowContext(ctx, `SELECT reference, created_at FROM swaps WHERE origin_asset=? ORDER BY created_at DESC, rowid DESC LIMIT 1`, asset).Scan(&reference, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, nil
	}
	return reference, fromUnix(created), err
}

// Counts returns the number of swaps per status.
func (s *Store) Counts(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM swaps GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out[st] = n
	}
	return out, rows.Err()
}
