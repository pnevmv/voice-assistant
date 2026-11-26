package llm_test

import (
	"bufio"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"unipd-voice-assistant/internal/llm"
)

func TestFileLedgerWritesOneJSONLinePerRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.jsonl")
	l, err := llm.NewFileLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		if err := l.Record(llm.UsageRecord{TS: time.Unix(0, 0).UTC(), RequestID: id, Status: "ok",
			Usage: llm.Usage{PromptTokens: 3, CostUSD: 0.5}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	l2, _ := llm.NewFileLedger(path) // reopening appends, never truncates
	_ = l2.Record(llm.UsageRecord{RequestID: "c", Status: "error", ErrorClass: "rate_limited"})
	_ = l2.Close()

	f, err := openFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var ids []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var r llm.UsageRecord
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("line not valid JSON: %v", err)
		}
		ids = append(ids, r.RequestID)
	}
	if len(ids) != 3 || ids[0] != "a" || ids[2] != "c" {
		t.Errorf("ids = %v", ids)
	}
}
