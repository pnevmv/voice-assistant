package deadlines

import (
	"testing"
)

func ptr[T any](v T) *T { return &v }

// The 2026 Medicina "anni successivi" call and its Proroga (real documents, 2026-12-10):
// the pre-immatricolazione deadline moves from 11 September to 17 September 2026; the date
// of the test (25 September 2026, 11:00) does not change.
func medicina() (call, notice []Deadline) {
	call = []Deadline{
		{ID: 1, DocumentID: 10, EventKey: "preenrolment_deadline", AppliesTo: "anni successivi", EndsOn: day(2026, 9, 11), DateText: "11 settembre 2026", SourceURL: "https://example.test/bando.pdf"},
		{ID: 2, DocumentID: 10, EventKey: "test_date", AppliesTo: "anni successivi", EndsOn: day(2026, 9, 25), DateText: "25 settembre 2026", SourceURL: "https://example.test/bando.pdf"},
	}
	notice = []Deadline{
		{ID: 3, DocumentID: 11, EventKey: "preenrolment_deadline", AppliesTo: "anni successivi", EndsOn: day(2026, 9, 17), DateText: "17 settembre 2026", SourceURL: "https://example.test/proroga.pdf"},
		{ID: 4, DocumentID: 11, EventKey: "test_date", AppliesTo: "anni successivi", EndsOn: day(2026, 9, 25), DateText: "25 settembre 2026", SourceURL: "https://example.test/proroga.pdf"},
	}
	return
}

func TestSupersedeMatchesByEventAndAudience(t *testing.T) {
	call, notice := medicina()
	linked, unmatched := Supersede(call, notice)
	if len(unmatched) != 0 || len(linked) != 2 {
		t.Fatalf("linked %d, unmatched %+v", len(linked), unmatched)
	}
	if linked[0].SupersedesID == nil || *linked[0].SupersedesID != 1 || *linked[1].SupersedesID != 2 {
		t.Errorf("each notice row must point at the call row of the same event: %+v", linked)
	}
	if call[0].SupersedesID != nil {
		t.Error("the call's rows must not change")
	}
}

func TestSupersedeRefusesToGuess(t *testing.T) {
	call, notice := medicina()
	notice[0].AppliesTo = "matricole" // a different audience: nothing to replace
	notice[1].EventKey = "graduation" // an event the call does not have
	notice = append(notice, Deadline{ID: 5, DocumentID: 11, EventKey: "test_date", AppliesTo: "anni successivi", EndsOn: day(2026, 9, 26)})
	call = append(call, Deadline{ID: 6, DocumentID: 10, EventKey: "test_date", AppliesTo: "anni successivi", EndsOn: day(2026, 9, 24)}) // two candidates
	linked, unmatched := Supersede(call, notice)
	if len(linked) != 0 || len(unmatched) != 3 {
		t.Errorf("no row may be linked on a guess: linked %d, unmatched %d (%+v)", len(linked), len(unmatched), unmatched)
	}
}

// The answer shows both: the original date and the new one, citing both documents.
func TestPresentShowsTheOriginalAndTheNewDate(t *testing.T) {
	call, notice := medicina()
	linked, _ := Supersede(call, notice)
	served := Present(append(append([]Deadline{}, call...), linked...), nil)
	if len(served) != 2 {
		t.Fatalf("two events, got %d: %+v", len(served), served)
	}
	pre := served[0] // preenrolment_deadline sorts first
	if pre.EventKey != "preenrolment_deadline" || pre.DateText != "17 settembre 2026" || pre.SourceURL != "https://example.test/proroga.pdf" {
		t.Errorf("the date in force is the notice's: %+v", pre.Deadline)
	}
	if len(pre.Previous) != 1 || pre.Previous[0].DateText != "11 settembre 2026" || pre.Previous[0].SourceURL != "https://example.test/bando.pdf" {
		t.Errorf("the original date and its document must be shown: %+v", pre.Previous)
	}
	// the unchanged date: the notice repeats it and is the row in force; the call's row is its Previous
	if served[1].EventKey != "test_date" || len(served[1].Previous) != 1 {
		t.Errorf("got %+v", served[1])
	}
}

func TestPresentWithoutANoticeShowsTheCallAlone(t *testing.T) {
	call, _ := medicina()
	served := Present(call, nil)
	if len(served) != 2 || len(served[0].Previous) != 0 {
		t.Errorf("%+v", served)
	}
}

func TestPresentFollowsAChainOfNotices(t *testing.T) {
	call, notice := medicina()
	first, _ := Supersede(call, notice[:1])
	second := Deadline{ID: 7, DocumentID: 12, EventKey: "preenrolment_deadline", AppliesTo: "anni successivi", EndsOn: day(2026, 9, 20), DateText: "20 settembre 2026", SourceURL: "https://example.test/proroga2.pdf"}
	second.SupersedesID = ptr(first[0].ID)
	rows := append(append([]Deadline{}, call[0]), first[0], second)
	served := Present(rows, nil)
	if len(served) != 1 || served[0].ID != 7 || len(served[0].Previous) != 2 || served[0].Previous[0].ID != 1 || served[0].Previous[1].ID != 3 {
		t.Errorf("want 20 Sept in force, with 11 Sept then 17 Sept before it: %+v", served)
	}
}

func TestPresentSurvivesACycleAndAMissingPredecessor(t *testing.T) {
	a := Deadline{ID: 1, EventKey: "x", AppliesTo: "all", EndsOn: day(2026, 9, 1), SupersedesID: ptr(int64(2))}
	b := Deadline{ID: 2, EventKey: "x", AppliesTo: "all", EndsOn: day(2026, 9, 2), SupersedesID: ptr(int64(1))}
	got := Present([]Deadline{a, b}, nil)
	if len(got) != 2 {
		t.Fatalf("a cycle must not hide a date: both rows are served, got %+v", got)
	}
	for _, g := range got {
		if len(g.Warnings) != 1 || g.Warnings[0] != ChainWarning || len(g.Previous) != 0 {
			t.Errorf("a cyclic row is served alone with the chain warning: %+v", g)
		}
	}
	orphan := Deadline{ID: 9, EventKey: "x", AppliesTo: "all", EndsOn: day(2026, 9, 3), SupersedesID: ptr(int64(404))} // predecessor not servable
	got = Present([]Deadline{orphan}, nil)
	if len(got) != 1 || len(got[0].Previous) != 0 {
		t.Errorf("an unservable predecessor is simply absent: %+v", got)
	}
}

func TestPresentAttachesWarnings(t *testing.T) {
	call, _ := medicina()
	got := Present(call, func(doc int64) []string {
		if doc == 10 {
			return []string{"a newer notice exists — check the source"}
		}
		return nil
	})
	if len(got[0].Warnings) != 1 || got[0].Warnings[0] != "a newer notice exists — check the source" {
		t.Errorf("%+v", got[0].Warnings)
	}
}

func TestPresentWarnsOfAnInconsistentDocument(t *testing.T) {
	call, _ := medicina()
	call[0].InconsistentDocument = true
	got := Present(call, nil)
	if len(got[0].Warnings) != 1 || got[0].Warnings[0] != InconsistentDateWarning || len(got[1].Warnings) != 0 {
		t.Errorf("only the flagged row carries the warning: %+v", got)
	}
}
