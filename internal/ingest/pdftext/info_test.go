package pdftext

import "testing"

func TestParseCreated(t *testing.T) {
	out := "Title:          x\nProducer:       Microsoft® Word 2016\nCreationDate:   Thu Jun 18 15:00:35 2026 CEST\nModDate:        Thu Jun 18 15:00:35 2026 CEST\nPages:          3\n"
	got := ParseCreated(out)
	if got == nil || got.Format("2006-01-02") != "2026-06-18" {
		t.Errorf("%v", got)
	}
	for _, bad := range []string{"", "Pages: 3\n", "CreationDate:\n", "CreationDate: not a date at all here\n"} {
		if ParseCreated(bad) != nil {
			t.Errorf("%q must give nil", bad)
		}
	}
}
