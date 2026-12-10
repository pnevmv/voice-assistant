package pdfscope

import (
	"testing"

	"unipd-voice-assistant/internal/ingest/discover"
)

func policy() discover.PDFPolicy {
	p := discover.PDFPolicy{
		CurrentYear:  "2026/27",
		ArchivePages: []string{`^/archivio-`},
		CurrentPages: []string{`^/(ammissioni-|avvisi-ammissione-|risultati-ammissione|contribuzione)`, `^/servizi/supporto-studio/borse-premi-studio/`},
		Fixtures:     []string{"https://wwwassets.unipd.it/sites/default/files/2026-07/Bando%20borse%20di%20studio%20regionali%202025-2026.pdf"},
	}
	p.Scholarship.Pages = []string{`^/borse-studio-regionali$`, `^/servizi/supporto-studio/borse-premi-studio/borse-studio-alloggi-sussidi-straordinari$`}
	p.Scholarship.Files = []string{`(?i)bors[ae][ _-]*(di[ _-]*)?stud`, `(?i)decreto[ _-]*ministeriale`}
	return p
}

func TestClassify(t *testing.T) {
	c, err := New(policy())
	if err != nil {
		t.Fatal(err)
	}
	const a = "https://wwwassets.unipd.it/sites/default/files/"
	hub := "/servizi/supporto-studio/borse-premi-studio/borse-studio-alloggi-sussidi-straordinari"
	tests := []struct {
		name   string
		link   PDFLink
		class  Class
		action Action
		year   string
		dl     bool
	}{
		{"current Italian call", PDFLink{URL: a + "2026-04/2026_Bando_L_Veterinaria_Anni_web.pdf", Texts: []string{"Bando di ammissione"}, Pages: []string{"/ammissioni-med-veterinaria"}}, ClassCurrentCall, ActionIngest, "2026/27", true},
		{"current English call: ingested, no deadlines", PDFLink{URL: a + "2026-04/Animal Care_non-EU.pdf", Texts: []string{"Call for admission"}, Pages: []string{"/ammissioni-animal-care"}}, ClassCurrentCall, ActionIngest, "", false},
		{"undated call on a current page", PDFLink{URL: a + "2026-05/Animal%20care_UE.pdf", Texts: []string{"Bando di ammissione"}, Pages: []string{"/ammissioni-animal-care"}}, ClassCurrentCall, ActionIngest, "", true},
		{"undated call elsewhere", PDFLink{URL: a + "2020-01/Bando.pdf", Texts: []string{"Bando"}, Pages: []string{"/chi-siamo"}}, ClassOther, ActionSkip, "", false},
		{"old year in the name", PDFLink{URL: a + "pdf_imported_files/Bando%20Contribuzione%20Esoneri%202023-24.pdf", Texts: []string{"Bando contribuzione"}, Pages: []string{"/contribuzione-studentesca"}}, ClassArchived, ActionSkip, "2023/24", false},
		{"double-encoded archive name", PDFLink{URL: a + "x/Bando%2520Borse%2520Studio%25202024-25.pdf", Texts: []string{"Bando Borse di studio"}, Pages: []string{"/archivio-bandi-contribuzione"}}, ClassArchived, ActionSkip, "2024/25", false},
		{"linked only from the archive, no year", PDFLink{URL: a + "x/Borsa_integrativa.pdf", Texts: []string{"disposizioni integrative"}, Pages: []string{"/archivio-bandi-contribuzione"}}, ClassArchived, ActionSkip, "", false},
		{"form", PDFLink{URL: a + "2026-05/Modulo_rinuncia.pdf", Texts: []string{"Modulo di rinuncia"}, Pages: []string{"/ammissioni-x"}}, ClassForm, ActionSkip, "", false},
		{"ranking is not ingested", PDFLink{URL: a + "2026-10/2026_Grad_1sel_Economia.pdf", Texts: []string{"Graduatoria I selezione - Economia"}, Pages: []string{"/ammissioni-esp-economia"}}, ClassOther, ActionSkip, "2026/27", false},
		{"scholarship ranking is not ingested either", PDFLink{URL: a + "2026-10/01_ISCRITTI_UE.pdf", Texts: []string{"Graduatoria matricole"}, Pages: []string{hub}}, ClassOther, ActionSkip, "", false},
		{"scholarship decree is ingested", PDFLink{URL: a + "2026-07/Decreto%20Ministeriale%20n.%20176%20del%2024-2-2026.pdf", Texts: []string{"Decreto paesi poveri 2026-2027"}, Pages: []string{hub}}, ClassOther, ActionIngest, "2026/27", false},
		{"scholarship table of the current year", PDFLink{URL: a + "2026-07/Tabella-distanze-geografiche-2026-27.pdf", Texts: []string{"Tabella"}, Pages: []string{hub}}, ClassOther, ActionIngest, "2026/27", false},
		{"a date is not a year", PDFLink{URL: a + "2026-07/Information Engineering 26-27_Updated on 22-07-2026.pdf", Texts: []string{"Information Engineering"}, Pages: []string{"/risultati-ammissione"}}, ClassOther, ActionSkip, "2026/27", false},
		{"2025 scholarship bando is a fixture, never ingested", PDFLink{URL: a + "2026-07/Bando%20borse%20di%20studio%20regionali%202025-2026.pdf", Texts: []string{"Bando Borse di studio"}, Pages: []string{"/archivio-bandi-contribuzione"}}, ClassArchived, ActionFixture, "2025/26", false},
		{"name and link text disagree", PDFLink{URL: a + "2026-04/1.BandoLocazione_2026ok.pdf", Texts: []string{"Bando locazione a.a.2025/26"}, Pages: []string{"/bando-sostegno-canone-locazione"}}, ClassArchived, ActionSkip, "2025/26", false},
		{"future call counts as current", PDFLink{URL: a + "2026-11/Avviso-di-selezione_ITA_27-28.pdf", Texts: []string{"Avviso di selezione"}, Pages: []string{"/avvisi-ammissione-x"}}, ClassCurrentCall, ActionIngest, "2027/28", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := c.Classify(tc.link)
			if r.Class != tc.class || r.Action != tc.action || r.Year != tc.year || r.Deadlines != tc.dl {
				t.Errorf("got class=%s action=%s year=%q deadlines=%v (%s); want %s %s %q %v", r.Class, r.Action, r.Year, r.Deadlines, r.Reason, tc.class, tc.action, tc.year, tc.dl)
			}
		})
	}
}

func TestConflictIsLowConfidence(t *testing.T) {
	c, _ := New(policy())
	r := c.Classify(PDFLink{URL: "https://wwwassets.unipd.it/sites/default/files/2026-04/1.BandoLocazione_2026ok.pdf", Texts: []string{"Bando locazione a.a.2025/26"}, Pages: []string{"/bando-sostegno-canone-locazione"}})
	if r.Confidence != "low" {
		t.Errorf("confidence = %q, want low so that a person reviews it", r.Confidence)
	}
}

func TestAcademicYearsIgnoresDatesAndCodes(t *testing.T) {
	for _, s := range []string{"updated on 22-07-2026", "2023_114_scienze", "versione 3-4", "1.5-2.6"} {
		if strong, _ := academicYears(s); len(strong) != 0 {
			t.Errorf("%q gave years %v", s, strong)
		}
	}
	for s, want := range map[string]int{"bando 2026-27": 2026, "borse 2019.20": 2019, "calendario 24-25": 2024, "tasse 2015 16": 2015, "2026/2027": 2026} {
		if strong, _ := academicYears(s); len(strong) != 1 || strong[0] != want {
			t.Errorf("%q gave %v, want [%d]", s, strong, want)
		}
	}
}

func TestPolicyValidation(t *testing.T) {
	if _, err := New(discover.PDFPolicy{}); err == nil {
		t.Error("a policy without current_year must be rejected")
	}
}
