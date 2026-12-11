// Command review is the small tool a person uses to decide what ingestion could not
// (ADR-0014, decisions 7 and 8): years of medium confidence or in conflict, versions and
// rows whose dates fall outside the window of their year, and notices whose amended call
// is not certain. Decisions need a reason and a reviewer, are stored in review_decisions,
// and are respected by the serving view.
//
//	review list    [-kind version|amendment|deadline]
//	review show    -kind K -id N
//	review approve -kind K -id N -reason "..." -reviewer NAME
//	review reject  -kind K -id N -reason "..." -reviewer NAME
//	review override -kind K -id N -value V -reason "..." -reviewer NAME
//
// -value is the academic year (2026/27) for a version and the id of the amended document
// for an amendment. The reviewer defaults to $REVIEWER.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"unipd-voice-assistant/internal/platform"
	"unipd-voice-assistant/internal/review"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("review: usage: review list|show|approve|reject|override [flags] (see the package comment)")
	}
	cmd := args[0]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	kind := fs.String("kind", "", "version, amendment or deadline")
	id := fs.Int64("id", 0, "id of the item")
	value := fs.String("value", "", "override: the academic year (version) or the id of the amended document (amendment)")
	reason := fs.String("reason", "", "why (required for a decision)")
	reviewer := fs.String("reviewer", os.Getenv("REVIEWER"), "who decides (default $REVIEWER)")
	envFile := fs.String("env", ".env", "env file to load (does not override the environment)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if err := platform.LoadDotEnv(*envFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if *reviewer == "" {
		*reviewer = os.Getenv("REVIEWER") // set by the env file
	}
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("review: DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()

	switch cmd {
	case "list":
		items, err := review.Pending(ctx, pool, *kind)
		if err != nil {
			return err
		}
		for _, it := range items {
			fmt.Printf("%-9s %-6d %s\n          %s\n", it.Kind, it.ID, it.URL, it.Summary)
		}
		fmt.Printf("%d item(s) waiting\n", len(items))
		return nil
	case "show":
		if *kind == "" || *id == 0 {
			return errors.New("review: show needs -kind and -id")
		}
		it, err := review.Show(ctx, pool, *kind, *id)
		if err != nil {
			return err
		}
		fmt.Printf("%s %d  %s\n%s\n", it.Kind, it.ID, it.URL, it.Summary)
		for _, e := range it.Evidence {
			fmt.Println("  " + e)
		}
		fmt.Println("decisions: " + strings.Join(it.Options, "; "))
		hist, err := review.History(ctx, pool, *kind, *id)
		if err != nil {
			return err
		}
		for _, h := range hist {
			fmt.Printf("  decided %s by %s: %s %s — %s\n", h.At.Format(time.RFC3339), h.Reviewer, h.Action, h.Value, h.Reason)
		}
		return nil
	case review.Approve, review.Reject, review.Override:
		if *kind == "" || *id == 0 {
			return fmt.Errorf("review: %s needs -kind and -id", cmd)
		}
		d := review.Decision{Kind: *kind, ID: *id, Action: cmd, Value: *value, Reason: *reason, Reviewer: *reviewer}
		if err := review.Decide(ctx, pool, d); err != nil {
			return err
		}
		fmt.Printf("%s %s %d: recorded (%s)\n", cmd, *kind, *id, *reviewer)
		return nil
	}
	return fmt.Errorf("review: unknown command %q", cmd)
}
