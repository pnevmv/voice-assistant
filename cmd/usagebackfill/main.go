// Command usagebackfill imports usage-log lines (the JSONL file written by the
// gateway, LLM_USAGE_LOG) that are missing from the llm_usage table, for example
// rows lost while Postgres was down. It is idempotent and safe to rerun.
//
//	go run ./cmd/usagebackfill -dry-run                      # what would be imported
//	go run ./cmd/usagebackfill -file data/llm_usage.jsonl    # import it
//
// Run it while the gateway is idle: a row still sitting in the gateway's buffer
// could otherwise be written by both. Reads DATABASE_URL (and the -env file).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"unipd-voice-assistant/internal/llm/pgledger"
	"unipd-voice-assistant/internal/platform"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "usagebackfill:", err)
		os.Exit(1)
	}
}

func run() error {
	envFile := flag.String("env", ".env", "env file to load (does not override the environment)")
	file := flag.String("file", "", "JSONL usage log (default: $LLM_USAGE_LOG)")
	dry := flag.Bool("dry-run", false, "report what would be imported and store nothing")
	batch := flag.Int("batch", 200, "rows per insert")
	flag.Parse()

	if err := platform.LoadDotEnv(*envFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	path := *file
	if path == "" {
		path = os.Getenv("LLM_USAGE_LOG")
	}
	if path == "" || path == "off" {
		return errors.New("no usage log: pass -file or set LLM_USAGE_LOG")
	}
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL is not set")
	}
	f, err := os.Open(path) //nolint:gosec // path is chosen by the operator
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("cannot reach Postgres: %w", err)
	}

	res, err := pgledger.Backfill(ctx, pool, f, pgledger.BackfillOptions{BatchSize: *batch, DryRun: *dry})
	verb := "inserted"
	if *dry {
		verb = "would insert"
	}
	fmt.Printf("%s: %d lines read, %s %d, already in llm_usage %d, duplicate lines %d, invalid lines %d\n",
		path, res.Lines, verb, res.Inserted, res.AlreadyPresent, res.DuplicateInFile, res.Invalid)
	return err
}
