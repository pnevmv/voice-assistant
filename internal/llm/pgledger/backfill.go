package pgledger

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/jackc/pgx/v5"

	"unipd-voice-assistant/internal/llm"
)

// DB is what Backfill needs: batch inserts and a query (*pgxpool.Pool).
type DB interface {
	Batcher
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// BackfillOptions tunes a backfill run.
type BackfillOptions struct {
	BatchSize int  // rows per insert (default 200)
	DryRun    bool // count what would be inserted, store nothing
}

// BackfillResult says what happened to every line of the file.
type BackfillResult struct {
	Lines           int // non-empty lines read
	Invalid         int // lines that are not a usable record (bad JSON, no request_id)
	DuplicateInFile int // the same record appearing twice in the file
	AlreadyPresent  int // records already in llm_usage
	Inserted        int // records stored (or that would be, in a dry run)
}

// rowKey identifies one call. request_id alone is not enough: callers may reuse
// an X-Request-Id, and skipping those rows would silently lose real spend. The
// timestamp is the router's start time, written identically to the JSONL line
// and to the table, so (request_id, ts) is exact for a replayed record. It is
// compared at microsecond precision because that is what timestamptz stores.
type rowKey struct {
	id string
	us int64
}

func keyOf(id string, ts time.Time) rowKey { return rowKey{id: id, us: ts.UTC().UnixMicro()} }

// Backfill imports JSONL ledger lines (the file ledger's format) that are
// missing from llm_usage, for example rows lost while Postgres was down. It is
// idempotent: running it again inserts nothing. Run it while the gateway is
// idle (or accept that rows still sitting in the gateway's buffer may be
// written twice). A failed insert stops the run; rerunning is safe.
func Backfill(ctx context.Context, db DB, r io.Reader, opts BackfillOptions) (BackfillResult, error) {
	if opts.BatchSize < 1 {
		opts.BatchSize = 200
	}
	var res BackfillResult
	seen := map[rowKey]bool{}
	var pending []llm.UsageRecord

	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		defer func() { pending = pending[:0] }()
		ids := make([]string, 0, len(pending))
		for _, rec := range pending {
			ids = append(ids, rec.RequestID)
		}
		present, err := existing(ctx, db, ids)
		if err != nil {
			return err
		}
		var fresh []llm.UsageRecord
		for _, rec := range pending {
			if present[keyOf(rec.RequestID, rec.TS)] {
				res.AlreadyPresent++
				continue
			}
			fresh = append(fresh, rec)
		}
		if !opts.DryRun && len(fresh) > 0 {
			if err := InsertAtomic(ctx, db, fresh); err != nil {
				return fmt.Errorf("insert batch: %w", err)
			}
		}
		res.Inserted += len(fresh)
		return nil
	}

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20) // lines carry the raw provider usage object
	for sc.Scan() {
		line := sc.Bytes()
		if len(trimSpace(line)) == 0 {
			continue
		}
		res.Lines++
		var rec llm.UsageRecord
		if err := json.Unmarshal(line, &rec); err != nil || rec.RequestID == "" || rec.TS.IsZero() {
			res.Invalid++
			continue
		}
		k := keyOf(rec.RequestID, rec.TS)
		if seen[k] {
			res.DuplicateInFile++
			continue
		}
		seen[k] = true
		pending = append(pending, rec)
		if len(pending) >= opts.BatchSize {
			if err := flush(); err != nil {
				return res, err
			}
		}
	}
	if err := sc.Err(); err != nil {
		return res, fmt.Errorf("read usage log: %w", err)
	}
	if err := flush(); err != nil {
		return res, err
	}
	return res, nil
}

func trimSpace(b []byte) []byte {
	for len(b) > 0 && (b[0] == ' ' || b[0] == '\t' || b[0] == '\r' || b[0] == '\n') {
		b = b[1:]
	}
	return b
}

// existing returns the keys already stored for the given request ids.
func existing(ctx context.Context, db DB, ids []string) (map[rowKey]bool, error) {
	rows, err := db.Query(ctx, `SELECT request_id, ts FROM llm_usage WHERE request_id = ANY($1)`, ids)
	if err != nil {
		return nil, fmt.Errorf("look up existing rows: %w", err)
	}
	defer rows.Close()
	out := map[rowKey]bool{}
	for rows.Next() {
		var id string
		var ts time.Time
		if err := rows.Scan(&id, &ts); err != nil {
			return nil, fmt.Errorf("look up existing rows: %w", err)
		}
		out[keyOf(id, ts)] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("look up existing rows: %w", errors.Join(err))
	}
	return out, nil
}
