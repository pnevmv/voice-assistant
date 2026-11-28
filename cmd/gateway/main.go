// Command gateway is the LLM gateway service. See docs/ARCHITECTURE.md §4.1.
package main

import (
	"fmt"
	"net/http"
	"os"

	"unipd-voice-assistant/internal/llm"
	"unipd-voice-assistant/internal/llm/gateway"
	"unipd-voice-assistant/internal/llm/gwconfig"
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

	// The usage log is best-effort accounting: "off" or empty disables it.
	var ledger llm.Ledger
	if lp := platform.String("LLM_USAGE_LOG", ""); lp != "" && lp != "off" {
		fl, err := llm.NewFileLedger(lp)
		if err != nil {
			return err
		}
		defer func() { _ = fl.Close() }()
		ledger = fl
		log.Info("usage log enabled", "path", lp)
	}

	built, err := gwconfig.Build(file, os.Getenv, ledger)
	if err != nil {
		return err
	}
	for _, w := range built.Skipped {
		log.Warn(w)
	}
	log.Info("gateway ready", "config", path, "aliases", built.Aliases, "cache", built.Cache != nil)

	mux := http.NewServeMux()
	gateway.New(built.Router, built.Aliases, nil, log).Routes(mux)
	return platform.Run(cfg, mux)
}
