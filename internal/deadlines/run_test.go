package deadlines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"unipd-voice-assistant/internal/llm/client"
)

type fakeLLM struct {
	mu    sync.Mutex
	reply []string // one reply per call
	calls []client.Request
	err   error
}

func (f *fakeLLM) Chat(_ context.Context, req client.Request) (*client.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	if f.err != nil {
		return nil, f.err
	}
	i := len(f.calls) - 1
	if i >= len(f.reply) {
		i = len(f.reply) - 1
	}
	return &client.Response{Content: f.reply[i]}, nil
}

func replyOf(cs ...Candidate) string {
	b, _ := json.Marshal(map[string]any{"deadlines": cs})
	return string(b)
}

func callText(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/medicina_anni_successivi_2026.excerpt.txt")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// What the real Medicina call says, as a good extractor reads it.
var (
	callPeriod = Candidate{EventKey: "preenrolment", AppliesTo: "later_years", StartsOn: "2026-09-01", EndsOn: "2026-09-11",
		DateText: "1 settembre (ore 12:00) – 11 settembre 2026 (ore 15:00)", SourceQuote: "nel periodo 1 settembre (ore 12:00) – 11 settembre 2026 (ore 15:00)"}
	callTest = Candidate{EventKey: "test", AppliesTo: "later_years", StartsOn: "2026-09-25", EndsOn: "2026-09-25", TimeOfDay: "11:00",
		DateText: "25 settembre 2026 alle ore 11:00", SourceQuote: "La prova di ammissione ha luogo il 25 settembre 2026 alle ore 11:00."}
)

func TestRunValidatesWhatTheModelProposes(t *testing.T) {
	hallucinated := callTest
	hallucinated.EventKey, hallucinated.SourceQuote = "test", "La prova di ammissione ha luogo il 26 settembre 2026 alle ore 11:00."
	hallucinated.StartsOn, hallucinated.EndsOn, hallucinated.DateText = "2026-09-26", "2026-09-26", "26 settembre 2026 alle ore 11:00"
	unlisted := callTest
	unlisted.EventKey = "graduation_ceremony"

	llm := &fakeLLM{reply: []string{replyOf(callPeriod, callTest, callTest, hallucinated, unlisted, unlisted)}}
	text := callText(t)
	res, err := Run(context.Background(), &LLMExtractor{LLM: llm}, Input{URL: "https://example.test/bando.pdf", Text: text, AcademicYear: "2026/27"})
	if err != nil {
		t.Fatal(err)
	}
	if len(llm.calls) != 1 {
		t.Fatalf("one window, one call, got %d", len(llm.calls))
	}
	// the period and the test pass; the test was said twice and is kept once; the invented
	// date is stored but cannot be served; the unlisted event is dropped and counted
	if len(res.Rows) != 3 || len(res.ValidRows) != 2 || len(res.Dropped) != 2 || res.Unlisted["graduation_ceremony"] != 2 {
		t.Fatalf("rows %d valid %d dropped %d unlisted %v", len(res.Rows), len(res.ValidRows), len(res.Dropped), res.Unlisted)
	}
	for _, r := range res.Rows {
		switch r.Row.EventKey {
		case "preenrolment", "test":
			if r.Row.DateText == hallucinated.DateText {
				if r.OK() || r.Row.QuoteChecked {
					t.Errorf("a quote that is not in the document must not verify: %+v", r)
				}
			} else if !r.OK() {
				t.Errorf("%s should pass: %v", r.Row.EventKey, r.Problems)
			}
		}
	}
	c := res.Counts
	if c.Candidates != 6 || c.Dropped != 2 || c.Rows != 3 || c.Failed["quote_not_verbatim"] != 1 || len(c.Repairs) != 0 {
		t.Errorf("counts: %s", c)
	}
	if !res.Verdict.Clean() || res.Verdict.Total != 2 {
		t.Errorf("verdict %+v", res.Verdict)
	}
	// rows come back in a stable order: event, audience, date
	if res.Rows[0].Row.EventKey != "preenrolment" {
		t.Errorf("order: %v", res.Rows[0].Row.EventKey)
	}

	// the prompt carries the vocabulary and the schema carries it as an enum
	req := llm.calls[0]
	sys := req.Messages[0].Content
	for _, k := range append(EventKeys(), AudienceKeys()...) {
		if !strings.Contains(sys, "- "+k+":") {
			t.Errorf("prompt lacks %q", k)
		}
	}
	if req.Model != "extract" || req.Purpose != "extract" || !strings.Contains(string(req.JSONSchema), `"preenrolment"`) || !strings.Contains(string(req.JSONSchema), `"later_years"`) {
		t.Errorf("request: model %q purpose %q schema %s", req.Model, req.Purpose, req.JSONSchema)
	}
	if !strings.Contains(req.Messages[1].Content, "Academic year: 2026/27") || strings.Contains(req.Messages[1].Content, "NOTICE") {
		t.Errorf("user message: %s", req.Messages[1].Content)
	}
}

func TestRunChecksTheDatesAgainstTheWindowOfTheYear(t *testing.T) {
	// the year of the call is right, the model's rows are right, but the document is
	// assigned the wrong year: most dates fall outside its window and the version is held
	llm := &fakeLLM{reply: []string{replyOf(callPeriod, callTest)}}
	res, err := Run(context.Background(), &LLMExtractor{LLM: llm}, Input{Text: callText(t), AcademicYear: "2024/25"})
	if err != nil || res.Verdict.VersionHold == "" {
		t.Fatalf("both dates outside 2024/25: the version must be held, got %+v %v", res.Verdict, err)
	}
}

func TestRunDoesNotCallTheExtractorForABlockedDocument(t *testing.T) {
	llm := &fakeLLM{reply: []string{replyOf()}}
	for _, in := range []Input{
		{Text: "x", AcademicYear: "2026/27", Blocked: "English document: deadlines come from the Italian original"},
		{Text: "x", AcademicYear: ""},
	} {
		res, err := Run(context.Background(), &LLMExtractor{LLM: llm}, in)
		if err != nil || res.Blocked == "" || len(res.Rows) != 0 {
			t.Errorf("%+v %v", res, err)
		}
	}
	if len(llm.calls) != 0 {
		t.Errorf("a blocked document must cost nothing, got %d calls", len(llm.calls))
	}
}

func TestRunTellsTheExtractorWhenTheDocumentAmendsACall(t *testing.T) {
	llm := &fakeLLM{reply: []string{replyOf()}}
	_, _ = Run(context.Background(), &LLMExtractor{LLM: llm}, Input{Text: "x", AcademicYear: "2026/27", Amending: true})
	if !strings.Contains(llm.calls[0].Messages[1].Content, "NOTICE") || !strings.Contains(llm.calls[0].Messages[0].Content, "OLD deadline") {
		t.Error("the notice must be flagged and the extension rule stated")
	}
}

func TestRunReportsAnExtractorFailure(t *testing.T) {
	boom := errors.New("gateway down")
	if _, err := Run(context.Background(), &LLMExtractor{LLM: &fakeLLM{err: boom}}, Input{Text: "x", AcademicYear: "2026/27"}); !errors.Is(err, boom) {
		t.Errorf("got %v", err)
	}
	if _, err := Run(context.Background(), &LLMExtractor{LLM: &fakeLLM{reply: []string{"not json"}}}, Input{Text: "x", AcademicYear: "2026/27"}); err == nil {
		t.Error("an answer that is not JSON is an error, not an empty list")
	}
	if _, err := (&LLMExtractor{}).Extract(context.Background(), Input{}); err == nil {
		t.Error("no client")
	}
}

func TestWindowsCutAtParagraphsAndNeverInsideACharacter(t *testing.T) {
	if got := windows("short", 100); len(got) != 1 || got[0] != "short" {
		t.Errorf("%q", got)
	}
	text := strings.Repeat("riga di testo con àèì\n", 5) + "\n\n" + strings.Repeat("altro paragrafo\n", 5) + "\n\n" + strings.Repeat("à", 50)
	got := windows(text, 60)
	if len(got) < 3 {
		t.Fatalf("expected several windows, got %d", len(got))
	}
	var joined strings.Builder
	for _, w := range got {
		if len(w) > 60 {
			t.Errorf("window of %d bytes exceeds 60", len(w))
		}
		if !strings.EqualFold(strings.ToValidUTF8(w, "�"), w) {
			t.Errorf("window cut inside a character: %q", w)
		}
		joined.WriteString(w)
	}
	if joined.String() != text {
		t.Error("windows must cover the text exactly, nothing lost")
	}
}

func TestExtractCallsOncePerWindowAndKeepsEveryCandidate(t *testing.T) {
	llm := &fakeLLM{reply: []string{replyOf(callPeriod), replyOf(callTest)}}
	text := strings.Repeat("a\n", 40) + "\n\n" + strings.Repeat("b\n", 40)
	cs, err := (&LLMExtractor{LLM: llm, WindowChars: 100}).Extract(context.Background(), Input{Text: text, AcademicYear: "2026/27"})
	if err != nil || len(llm.calls) != 2 || len(cs) != 2 {
		t.Fatalf("calls %d candidates %d %v", len(llm.calls), len(cs), err)
	}
}

// Seen live on the real call: the pre-immatricolazione period and, pages later, "Dopo il
// termine perentorio delle ore 15.00 del 11 settembre 2026, il collegamento viene
// disattivato". Both are the same event ending on the same day.
func TestACutoffThatRestatesThePeriodIsNotASecondRow(t *testing.T) {
	text := callText(t) + "\nDopo il termine perentorio delle ore 15.00 del 11 settembre 2026, il collegamento viene disattivato.\n"
	cutoff := Candidate{EventKey: "preenrolment", AppliesTo: "later_years", EndsOn: "2026-09-11", TimeOfDay: "15:00",
		DateText: "11 settembre 2026", SourceQuote: "Dopo il termine perentorio delle ore 15.00 del 11 settembre 2026, il collegamento viene disattivato."}
	otherAudience := cutoff
	otherAudience.AppliesTo = "first_year"
	otherDay := cutoff
	otherDay.EndsOn, otherDay.SourceQuote, otherDay.DateText = "2026-09-12", "Dopo il termine perentorio delle ore 15.00 del 12 settembre 2026, il collegamento viene disattivato.", "12 settembre 2026"
	res, err := Run(context.Background(), canned{[]Candidate{callPeriod, cutoff, otherAudience, otherDay}}, Input{Text: text + "\n" + otherDay.SourceQuote, AcademicYear: "2026/27"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range res.Rows {
		got = append(got, r.Row.AppliesTo+" "+isoDay(r.Row.StartsOn)+".."+isoDay(r.Row.EndsOn))
	}
	// the restated cut-off is gone (also the one given for another audience: the audience is an
	// attribute of a fact, not part of its identity); the other day is a different fact
	want := "[later_years 2026-09-01..2026-09-11 later_years ..2026-09-12]"
	if fmtList(got) != want {
		t.Errorf("rows %v", got)
	}
}

func fmtList(s []string) string { return "[" + strings.Join(s, " ") + "]" }

type canned struct{ cs []Candidate }

func (c canned) Extract(context.Context, Input) ([]Candidate, error) { return c.cs, nil }

func TestRepairsAreCountedAndSummed(t *testing.T) {
	text := callText(t) + "\nDopo il termine perentorio delle ore 15.00 del 11 settembre 2026, il collegamento viene disattivato.\n"
	tidy := callTest
	tidy.DateText = "25 sett. 2026"
	cutoff := Candidate{EventKey: "preenrolment", AppliesTo: "later_years", EndsOn: "2026-09-11", DateText: "11 settembre 2026",
		SourceQuote: "Dopo il termine perentorio delle ore 15.00 del 11 settembre 2026, il collegamento viene disattivato."}
	period := callPeriod
	period.TimeOfDay = "12:00"
	res, err := Run(context.Background(), canned{[]Candidate{period, tidy, cutoff}}, Input{Text: text, AcademicYear: "2026/27"})
	if err != nil {
		t.Fatal(err)
	}
	r := res.Counts.Repairs
	if r[RepairPeriodTime] != 1 || r[RepairDateText] != 1 || r[RepairRestatedCutoff] != 1 || r[RepairExtensionWindow] != 0 {
		t.Fatalf("%s", res.Counts)
	}
	total := NewCounts()
	total.Add(res.Counts)
	total.Add(res.Counts)
	if total.Repairs[RepairPeriodTime] != 2 || total.Candidates != 6 || !strings.Contains(total.String(), "period_time_dropped=2") {
		t.Errorf("%s", total)
	}
	var zero Counts
	zero.Add(res.Counts) // the zero value is usable
	if zero.Rows != res.Counts.Rows {
		t.Error("zero Counts")
	}
}

// sequence returns a different candidate list on each call: the model is not deterministic.
type sequence struct {
	lists [][]Candidate
	n     int
}

func (s *sequence) Extract(context.Context, Input) ([]Candidate, error) {
	l := s.lists[s.n%len(s.lists)]
	s.n++
	return l, nil
}

func TestAMajorityOfRunsDecidesAndTheVoteIsRecorded(t *testing.T) {
	text := callText(t)
	other := callTest
	other.EndsOn, other.StartsOn = "2026-09-26", "2026-09-26"
	other.SourceQuote, other.DateText = "La prova di ammissione ha luogo il 25 settembre 2026 alle ore 11:00.", "25 settembre 2026"
	// callPeriod in all three runs, callTest in two, a row that fails validation in one
	bad := callTest
	bad.SourceQuote = "una frase che non c'è"
	ex := &sequence{lists: [][]Candidate{{callPeriod, callTest, bad}, {callPeriod, callTest}, {callPeriod}}}
	res, err := Run(context.Background(), ex, Input{Text: text, AcademicYear: "2026/27", Runs: 3})
	if err != nil {
		t.Fatal(err)
	}
	votes := map[string]string{}
	for _, r := range res.Rows {
		votes[r.Row.EventKey+"/"+isoDay(r.Row.EndsOn)] = fmt.Sprintf("%d/%d ok=%v", r.Row.Votes, r.Row.Runs, r.OK())
	}
	if votes["preenrolment/2026-09-11"] != "3/3 ok=true" || votes["test/2026-09-25"] != "2/3 ok=true" {
		t.Errorf("%v", votes)
	}
	if res.Counts.Runs != 3 || res.Counts.Unstable != 0 || len(res.ValidRows) != 2 {
		t.Errorf("%s", res.Counts)
	}
	// a row found in only one of three runs is not kept
	ex = &sequence{lists: [][]Candidate{{callPeriod, callTest}, {callPeriod}, {callPeriod}}}
	res, _ = Run(context.Background(), ex, Input{Text: text, AcademicYear: "2026/27", Runs: 3})
	if len(res.Rows) != 1 || res.Counts.Unstable != 1 || res.Rows[0].Row.EventKey != "preenrolment" {
		t.Errorf("1 of 3 is a minority: %+v %s", res.Rows, res.Counts)
	}
	// two runs need both: a majority of two is two
	ex = &sequence{lists: [][]Candidate{{callPeriod, callTest}, {callPeriod}}}
	res, _ = Run(context.Background(), ex, Input{Text: text, AcademicYear: "2026/27", Runs: 2})
	if len(res.Rows) != 1 || res.Counts.Unstable != 1 {
		t.Errorf("2 runs: %s", res.Counts)
	}
	// one run, no vote: every valid row has 1 of 1
	ex = &sequence{lists: [][]Candidate{{callPeriod, callTest}}}
	res, _ = Run(context.Background(), ex, Input{Text: text, AcademicYear: "2026/27"})
	if len(res.Rows) != 2 || res.Rows[0].Row.Votes != 1 || res.Rows[0].Row.Runs != 1 || res.Counts.Runs != 1 {
		t.Errorf("%+v", res.Rows)
	}
	_ = other
}

func TestSectionsCutAtHeadingsMergeSmallOnesAndLoseNothing(t *testing.T) {
	var b strings.Builder
	b.WriteString("UNIVERSITÀ DEGLI STUDI DI PADOVA\n\n1. INFORMAZIONI GENERALI\n" + strings.Repeat("testo generale della sezione uno\n", 60))
	b.WriteString("2. Domanda di riconoscimento crediti e modalità di valutazione\n" + strings.Repeat("testo della sezione due con le scadenze\n", 40))
	b.WriteString("Art. 3 Scadenze\nnel periodo 1 settembre – 11 settembre 2026\n")
	b.WriteString("Art. 4 Altro\nbreve\n")
	text := b.String()
	got := sections(text, 1500, 12000)
	if len(got) < 3 {
		t.Fatalf("expected several sections, got %d", len(got))
	}
	for i, s := range got {
		if len(s) > 12000 {
			t.Errorf("section %d too long", i)
		}
	}
	joined := strings.Join(got, "\n")
	for _, want := range []string{"1. INFORMAZIONI GENERALI", "2. Domanda di riconoscimento", "Art. 3 Scadenze", "nel periodo 1 settembre – 11 settembre 2026"} {
		if !strings.Contains(joined, want) {
			t.Errorf("lost %q", want)
		}
	}
	// the small articles are merged with a neighbour, not sent alone
	for _, s := range got {
		if strings.HasPrefix(strings.TrimSpace(s), "Art. 4") && len(s) < 100 {
			t.Errorf("a tiny section was sent alone: %q", s)
		}
	}
	// a section over the maximum is cut into windows; nothing is lost
	long := "1. TITOLO\n" + strings.Repeat("riga lunga di testo qualsiasi\n", 800)
	parts := sections(long, 4000, 5000)
	if len(parts) < 4 || strings.Count(strings.Join(parts, ""), "riga lunga") != 800 {
		t.Errorf("%d parts, %d lines", len(parts), strings.Count(strings.Join(parts, ""), "riga lunga"))
	}
	// no headings at all: one piece up to the maximum
	if p := sections(strings.Repeat("testo semplice in minuscolo\n", 10), 4000, 12000); len(p) != 1 {
		t.Errorf("%d", len(p))
	}
}

func TestExtractAsksOncePerSectionConcurrently(t *testing.T) {
	text := "1. PRIMA SEZIONE\n" + strings.Repeat("a\n", 3000) + "2. SECONDA SEZIONE\n" + strings.Repeat("b\n", 3000) + "3. TERZA SEZIONE\n" + strings.Repeat("c\n", 3000)
	llm := &fakeLLM{reply: []string{replyOf(callPeriod)}}
	cs, err := (&LLMExtractor{LLM: llm, Chunking: ChunkSection, SectionChars: 4000, Concurrency: 3}).Extract(context.Background(), Input{Text: text, AcademicYear: "2026/27"})
	if err != nil || len(llm.calls) != 3 || len(cs) != 3 {
		t.Fatalf("calls %d candidates %d %v", len(llm.calls), len(cs), err)
	}
	llm = &fakeLLM{reply: []string{replyOf()}}
	_, _ = (&LLMExtractor{LLM: llm, Chunking: ChunkWindow, WindowChars: 100}).Extract(context.Background(), Input{Text: strings.Repeat("riga\n\n", 200)})
	if len(llm.calls) < 5 {
		t.Errorf("window chunking is still available: %d calls", len(llm.calls))
	}
}

// Seen live: the same enrolment window came back as "all", "later_years" and "first_year" in
// different runs. The fact is the same; the audience is decided by plurality, a tie is "all".
func TestRunsThatDisagreeOnTheAudienceStillAgreeOnTheFact(t *testing.T) {
	as := func(aud string) Candidate { c := callTest; c.AppliesTo = aud; return c }
	run := func(lists ...[]Candidate) Result {
		res, err := Run(context.Background(), &sequence{lists: lists}, Input{Text: callText(t), AcademicYear: "2026/27", Runs: len(lists)})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := run([]Candidate{as("first_year")}, []Candidate{as("later_years")}, []Candidate{as("later_years")})
	if len(res.Rows) != 1 || res.Rows[0].Row.AppliesTo != "later_years" || res.Rows[0].Row.Votes != 3 || res.Counts.Repairs[RepairAudienceVote] != 1 {
		t.Errorf("plurality: %+v %s", res.Rows, res.Counts)
	}
	res = run([]Candidate{as("first_year")}, []Candidate{as("later_years")}, []Candidate{as("italian_title")})
	if len(res.Rows) != 1 || res.Rows[0].Row.AppliesTo != "all" || res.Counts.Repairs[RepairAudienceTie] != 1 {
		t.Errorf("a three-way tie is all: %+v %s", res.Rows, res.Counts)
	}
	res = run([]Candidate{as("later_years")}, []Candidate{as("later_years")}, []Candidate{as("later_years")})
	if len(res.Rows) != 1 || res.Rows[0].Row.AppliesTo != "later_years" || len(res.Counts.Repairs) != 0 {
		t.Errorf("agreement needs no repair: %s", res.Counts)
	}
	// a day written as a day in one run and as a cut-off in another is one fact
	day := as("later_years")
	cut := day
	cut.StartsOn = ""
	res = run([]Candidate{day}, []Candidate{cut}, []Candidate{day})
	if len(res.Rows) != 1 || res.Rows[0].Row.Votes != 3 {
		t.Errorf("one fact: %+v", res.Rows)
	}
}
