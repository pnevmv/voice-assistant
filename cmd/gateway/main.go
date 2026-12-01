// Command gateway is the LLM gateway service. See docs/ARCHITECTURE.md §4.1.
package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"time"

	"unipd-voice-assistant/internal/llm"
	"unipd-voice-assistant/internal/llm/gateway"
	"unipd-voice-assistant/internal/llm/gwconfig"
	"unipd-voice-assistant/internal/llm/pgledger"
	"unipd-voice-assistant/internal/platform"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "gateway:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg := platform.LoadBase("gateway")
	log := platform.NewLogger(cfg)

	path := platform.String("GATEWAY_CONFIG_FILE", "config/gateway.local.yaml")
	file, err := gwconfig.Load(path)
	if err != nil {
		return err
	}

	// Usage accounting is best effort and must never fail a request: a JSONL file
	// (LLM_USAGE_LOG, "off"/empty disables) and Postgres (llm_usage, needs
	// DATABASE_URL; LLM_USAGE_DB=off disables). Both can be on: the file survives
	// a database outage.
	metrics := gateway.NewMetrics()
	var ledgers []llm.Ledger
	if lp := platform.String("LLM_USAGE_LOG", ""); lp != "" && lp != "off" {
		fl, err := llm.NewFileLedger(lp)
		if err != nil {
			return err
		}
		defer func() { _ = fl.Close() }()
		ledgers = append(ledgers, fl)
		log.Info("usage log file enabled", "path", lp)
	}
	if cfg.DatabaseURL != "" && platform.String("LLM_USAGE_DB", "on") != "off" {
		pl, pool, err := pgledger.New(context.Background(), cfg.DatabaseURL, pgledger.Config{Log: log})
		if err != nil {
			return err
		}
		defer pool.Close() // runs after the ledger below has flushed
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := pl.Close(ctx); err != nil {
				log.Warn("usage ledger shutdown", "err", err)
			}
			st := pl.Stats()
			log.Info("usage ledger stopped", "written", st.Written, "dropped", st.Dropped, "failed", st.Failed)
		}()
		ledgers = append(ledgers, pl)
		metrics.AddCounterFunc("llm_ledger_written_total", "Usage records written to Postgres.", func() float64 { return float64(pl.Stats().Written) })
		metrics.AddCounterFunc("llm_ledger_dropped_total", "Usage records dropped because the buffer was full.", func() float64 { return float64(pl.Stats().Dropped) })
		metrics.AddCounterFunc("llm_ledger_failed_total", "Usage records Postgres could not store after retries.", func() float64 { return float64(pl.Stats().Failed) })
		log.Info("usage ledger to Postgres enabled")
	}
	ledger := llm.Multi(ledgers...)

	built, err := gwconfig.Build(file, os.Getenv, ledger)
	if err != nil {
		return err
	}
	for _, w := range built.Skipped {
		log.Warn(w)
	}
	log.Info("gateway ready", "config", path, "aliases", built.Aliases, "cache", built.Cache != nil)

	mux := http.NewServeMux()
	gateway.New(built.Router, built.Aliases, metrics, log).Routes(mux)
	return platform.Run(cfg, mux)
}
