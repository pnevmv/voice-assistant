package pdfscope

import (
	"os"
	"strings"
	"testing"
)

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCompactIgnoresLetterSpacing(t *testing.T) {
	spaced := "B AND O P E R L ’ A SS EG N A ZIONE DI CO NTRIBUT I"
	if got, want := Compact(spaced), "bandoperlassegnazionedicontributi"; got != want {
		t.Errorf("Compact = %q, want %q", got, want)
	}
	if Compact("Bando per l’assegnazione di contributi") != Compact(spaced) {
		t.Error("the same title, letter-spaced and not, must compact to the same string")
	}
}

func TestIsLetterSpaced(t *testing.T) {
	for line, want := range map[string]bool{
		"B AND O P E R L ’ A SS EG N A ZIONE DI CO NTRIBUT I":                  true,
		"SO ST EN U T E D A G LI S T U D ENT I U NIV ERSITARI PER L’ANNO 2026": true,
		"Le studentesse e gli studenti iscritte/i per l’a.a.2025/26 ai corsi":  false,
		"ART. 2 MODALITÀ DI PRESENTAZIONE E SCADENZA ........................": false,
		"BANDO DI AMMISSIONE": false,
		"PRIMO DEI CORSI DI LAUREA MAGISTRALE A CICLO UNICO IN MEDICINA E":   false, // a real title with many short words
		"CHIRUGIA – SEDE DI PADOVA - MEDICINA E CHIRURGIA – SEDE DI TREVISO": false,
		"a b c": false, // a run of three lowercase letters is not a letter-spaced title
	} {
		if got := IsLetterSpaced(line); got != want {
			t.Errorf("IsLetterSpaced(%q) = %v, want %v", line, got, want)
		}
	}
}

// The real heading of the 2026 rent-contribution bando, in both pdftotext modes: a
// call for the CALENDAR year 2026, letter-spaced in the extracted text.
func TestReadHeadingRentBando(t *testing.T) {
	for _, mode := range []string{"default", "layout"} {
		t.Run(mode, func(t *testing.T) {
			h := ReadHeading(fixture(t, "rent_bando_2026.p1."+mode+".txt"))
			if h.Type != KindCall {
				t.Errorf("type = %q, want call", h.Type)
			}
			if !h.LetterSpaced {
				t.Error("the heading is letter-spaced in the extracted text")
			}
			if h.YearKind != YearCalendar || h.CalendarYear != 2026 {
				t.Errorf("year = %q %d, want calendar 2026 (compact: %s)", h.YearKind, h.CalendarYear, h.Compact)
			}
			if h.AcademicYear != "2025/26" {
				t.Errorf("mapped academic year = %q, want 2025/26", h.AcademicYear)
			}
			if !strings.Contains(h.Compact, "locazioneabitativa") {
				t.Errorf("the whole title block should be read, got %q", h.Compact)
			}
			if h.Conflict != "" {
				t.Errorf("unexpected conflict: %s", h.Conflict)
			}
		})
	}
}

func TestReadHeadingTolerance(t *testing.T) {
	tests := []struct {
		name, text string
		kind       Kind
		yk         YearKind
		ay         string
		cal        int
	}{
		{"academic, spelled out", "UNIVERSITÀ DEGLI STUDI DI PADOVA\n\nBANDO DI AMMISSIONE\nAL CORSO DI LAUREA ANNO ACCADEMICO 2026/2027\n", KindCall, YearAcademic, "2026/27", 0},
		{"academic, a.a.", "Avviso di ammissione a.a. 2026-27\n", KindCall, YearAcademic, "2026/27", 0},
		{"letter-spaced academic", "A V V I S O D I A M M I S S I O N E A . A . 2 0 2 6 / 2 7\n", KindCall, YearAcademic, "2026/27", 0},
		{"calendar", "Bando per i contributi per l'anno 2027\n", KindCall, YearCalendar, "2026/27", 2027},
		{"no year", "Bando di ammissione ai corsi\n", KindCall, "", "", 0},
		{"not a call", "REGOLAMENTO DIDATTICO\nanno accademico 2026/27\n", KindRule, YearAcademic, "2026/27", 0},
		{"a word that only contains the keyword", "L'abbandono degli studi\n", KindUnknown, "", "", 0},
		{"unrecognised", "Informazioni generali sul corso\n", KindUnknown, "", "", 0},
		{"a year in the body is not the call's year", "Bando di ammissione ai corsi\n\nPREMESSE\nper l'anno 2031\n", KindCall, "", "", 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := ReadHeading(tc.text)
			if h.Type != tc.kind || h.YearKind != tc.yk || h.AcademicYear != tc.ay || h.CalendarYear != tc.cal {
				t.Errorf("got type=%q kind=%q ay=%q cal=%d (compact %q); want %q %q %q %d", h.Type, h.YearKind, h.AcademicYear, h.CalendarYear, h.Compact, tc.kind, tc.yk, tc.ay, tc.cal)
			}
		})
	}
}

func TestReadHeadingConflict(t *testing.T) {
	h := ReadHeading("Bando per l'anno 2026 a.a. 2026/27\n")
	if h.Conflict == "" || h.AcademicYear != "" {
		t.Errorf("a heading with both kinds of year must be a conflict with no year: %+v", h)
	}
}

func TestCalendarMapping(t *testing.T) {
	if got := AcademicYearOfCalendar(2026); got != "2025/26" {
		t.Errorf("2026 maps to %s, want 2025/26 (the year running when 2026 begins)", got)
	}
	if got := AcademicYearOfCalendar(2027); got != "2026/27" {
		t.Errorf("2027 maps to %s, want 2026/27", got)
	}
	if got := CalendarYearsOf("2026/27"); len(got) != 1 || got[0] != 2027 {
		t.Errorf("CalendarYearsOf(2026/27) = %v, want [2027]", got)
	}
}

func TestDetectLanguage(t *testing.T) {
	it := fixture(t, "rent_bando_2026.p1.default.txt")
	if got := DetectLanguage(it); got != "it" {
		t.Errorf("Italian page detected as %q", got)
	}
	en := "The application must be submitted by the deadline. Students who are enrolled in the programme will be ranked, and the call is open to applicants from the European Union."
	if got := DetectLanguage(en); got != "en" {
		t.Errorf("English text detected as %q", got)
	}
	if got := DetectLanguage(fixture(t, "rent_bando_2026.art2.default.txt")); got != "it" {
		t.Errorf("the Art. 2 excerpt detected as %q", got)
	}
	if got := DetectLanguage("Bando 2026"); got != "" {
		t.Errorf("a few words cannot be told apart, got %q", got)
	}
}

func TestCheckParsed(t *testing.T) {
	c, err := New(policy())
	if err != nil {
		t.Fatal(err)
	}
	ingested := func(year string) Result {
		return Result{Action: ActionIngest, Class: ClassCurrentCall, Kind: KindCall, Year: year, YearExplicit: year != "", Reason: "test"}
	}
	rent := fixture(t, "rent_bando_2026.p1.default.txt")
	current := "BANDO DI AMMISSIONE AL CORSO DI LAUREA\nANNO ACCADEMICO 2026/27\n\nIl presente bando disciplina le modalità di ammissione degli studenti ai corsi di studio, con la domanda da presentare entro il termine previsto per la selezione e che non può essere prorogato.\n"

	t.Run("Italian current-year call: deadlines allowed", func(t *testing.T) {
		pc := c.CheckParsed(ingested("2026/27"), current)
		if !pc.DeadlinesAllowed || !pc.Current || pc.Lang != "it" {
			t.Errorf("want allowed, got %+v", pc)
		}
	})
	t.Run("the rent bando is a call for 2025/26: not current, no deadlines", func(t *testing.T) {
		pc := c.CheckParsed(ingested(""), rent)
		if pc.DeadlinesAllowed || pc.Current || pc.AcademicYear != "2025/26" || pc.Heading.YearKind != YearCalendar {
			t.Errorf("got %+v", pc)
		}
	})
	t.Run("a file named English that is Italian is judged on its text", func(t *testing.T) {
		r := ingested("2026/27")
		r.Link.URL = "https://wwwassets.unipd.it/sites/default/files/2026-05/EN_2026_Istruzioni.pdf"
		if pc := c.CheckParsed(r, current); !pc.DeadlinesAllowed {
			t.Errorf("parsed language must decide, got %+v", pc)
		}
	})
	t.Run("an English call gets no deadlines", func(t *testing.T) {
		en := "CALL FOR ADMISSION\nacademic year 2026/27\n\nThe application must be submitted by the deadline and the students will be ranked. This call is for the applicants of the programme.\n"
		en = strings.Replace(en, "academic year 2026/27", "a.a. 2026/27", 1)
		pc := c.CheckParsed(ingested("2026/27"), en)
		if pc.DeadlinesAllowed || pc.Lang != "en" {
			t.Errorf("got %+v", pc)
		}
	})
	t.Run("the file name and the heading disagree", func(t *testing.T) {
		if pc := c.CheckParsed(ingested("2027/28"), current); pc.DeadlinesAllowed {
			t.Errorf("a contradiction must not be guessed away: %+v", pc)
		}
	})
	t.Run("not ingested by the scope rule", func(t *testing.T) {
		r := ingested("2026/27")
		r.Action = ActionSkip
		if pc := c.CheckParsed(r, current); pc.DeadlinesAllowed {
			t.Errorf("got %+v", pc)
		}
	})
}

func TestEligibilityYears(t *testing.T) {
	got := EligibilityYears(fixture(t, "rent_bando_2026.p1.default.txt"))
	if len(got) != 1 || got[0] != "2025/26" {
		t.Errorf("the rent bando names 2025/26 (as a.a.2025/26 and 2025/2026), got %v", got)
	}
	if got := EligibilityYears("a.a. 2026/27 e anno accademico 2025/2026 e a.a. 2026/29"); len(got) != 2 || got[0] != "2026/27" || got[1] != "2025/26" {
		t.Errorf("got %v: a non-consecutive pair is not a year", got)
	}
}

func TestCalendarMappingIsCheckedAgainstTheBody(t *testing.T) {
	c, _ := New(policy())
	r := Result{Action: ActionIngest, Class: ClassCurrentCall, Kind: KindCall, Reason: "test"}
	rent := fixture(t, "rent_bando_2026.p1.default.txt")

	t.Run("the verified document confirms the mapping", func(t *testing.T) {
		pc := c.CheckParsed(r, rent)
		if !pc.MappingConfirmed || pc.NeedsReview {
			t.Errorf("want confirmed and no review: %+v", pc)
		}
	})
	t.Run("a body that names another academic year is flagged, not silently mapped", func(t *testing.T) {
		other := strings.ReplaceAll(rent, "2025/26", "2026/27")
		other = strings.ReplaceAll(other, "2025/2026", "2026/2027")
		pc := c.CheckParsed(r, other)
		if !pc.NeedsReview || pc.MappingConfirmed || pc.DeadlinesAllowed {
			t.Errorf("want review and no deadlines: %+v", pc)
		}
		if !strings.Contains(strings.Join(pc.Notes, " "), "maps to 2025/26") {
			t.Errorf("the note must say what conflicts: %v", pc.Notes)
		}
	})
	t.Run("a body with no eligibility year warns, and blocks nothing by itself", func(t *testing.T) {
		text := "BANDO PER I CONTRIBUTI PER L'ANNO 2027\n\nIl presente bando disciplina l'assegnazione dei contributi per le spese degli studenti, con la domanda da presentare entro il termine previsto, e che non può essere prorogata.\n"
		pc := c.CheckParsed(r, text)
		if pc.NeedsReview || pc.MappingConfirmed || len(pc.Warnings) != 1 {
			t.Errorf("want one warning, no review, not confirmed: %+v", pc)
		}
		if !pc.DeadlinesAllowed {
			t.Errorf("2027 maps to 2026/27, the current year; the missing confirmation is a warning: %+v", pc)
		}
	})
	t.Run("a heading with both kinds of year goes to review", func(t *testing.T) {
		pc := c.CheckParsed(r, "Bando per l'anno 2026 a.a. 2026/27\n")
		if !pc.NeedsReview {
			t.Errorf("got %+v", pc)
		}
	})
	t.Run("a file name that contradicts the heading goes to review", func(t *testing.T) {
		rr := r
		rr.Year, rr.YearExplicit = "2027/28", true
		if pc := c.CheckParsed(rr, "BANDO DI AMMISSIONE\nANNO ACCADEMICO 2026/27\n"); !pc.NeedsReview {
			t.Errorf("got %+v", pc)
		}
	})
	t.Run("an academic call is not checked against eligibility", func(t *testing.T) {
		pc := c.CheckParsed(r, "BANDO DI AMMISSIONE\nANNO ACCADEMICO 2026/27\nper gli iscritti all'a.a. 2025/26\n")
		if pc.NeedsReview || pc.MappingConfirmed {
			t.Errorf("got %+v", pc)
		}
	})
}

func TestHeadingTypesOfTheRealCorpus(t *testing.T) {
	tests := []struct {
		name, text string
		kind       Kind
		ay         string
	}{
		{"Italian avviso, year line above the keyword", "SCUOLA DI ECONOMIA E SCIENZE POLITICHE\nCORSI DI LAUREA MAGISTRALE AD ACCESSO LIBERO CON REQUISITI\nA.A. 2026/27\nSCUOLA DI ECONOMIA E SCIENZE POLITICHE\nAVVISO DI AMMISSIONE\nSelezione riservata ai candidati\n", KindCall, "2026/27"},
		{"English call of admission, A.Y.", "SCHOOL OF ECONOMICS AND POLITICAL SCIENCE\nOPEN ACCESS MASTER'S DEGREE COURSES WITH REQUIREMENTS\nA.Y. 2026/27\nSCUOLA DI ECONOMIA E SCIENZE POLITICHE\nCALL OF ADMISSION\nSelection reserved for candidates\n", KindCall, "2026/27"},
		{"English call for admission", "AMMINISTRAZIONE CENTRALE\nAREA RELAZIONI INTERNAZIONALI\nMaster's degree in Applied Psychology\nCall for admission for non-EU students residing abroad\n", KindCall, ""},
		{"scholarship competition (Italian)", "CONCORSO PER L’ASSEGNAZIONE\nDELLE BORSE DI STUDIO\nREGIONALI\nA.A. 2026/2027\n", KindCall, "2026/27"},
		{"scholarship competition (English)", "COMPETITION FOR THE AWARD\nOF REGIONAL SCHOLARSHIPS\nA.Y. 2026/2027\n", KindCall, "2026/27"},
		{"year at the very top of a cover page", "A.A. 2026/27\nSCUOLA\nDI INGEGNERIA\nCORSO DI LAUREA MAGISTRALE A CICLO UNICO IN INGEGNERIA\nEDILE-ARCHITETTURA\nSCUOLA DI INGEGNERIA\nsommario\nscadenze\nBANDO DI AMMISSIONE\nCorso di Laurea\n", KindCall, "2026/27"},
		{"instructions are a notice, not a call", "AMMINISTRAZIONE CENTRALE\nAREA RELAZIONI INTERNAZIONALI\nBachelor's degree in Biology\nInstructions for candidates\nAs indicated in the call for applications, previously published\n", KindNotice, ""},
		{"confirmation of a recovery selection is a notice", "AMMINISTRAZIONE CENTRALE\nUFFICIO CARRIERE STUDENTI\nAnno accademico 2026/27\nConferma attivazione selezione di recupero\nAnimal Care\n", KindNotice, "2026/27"},
		{"an extension of deadlines is a notice even if a body line starts with Bando", "AMMINISTRAZIONE CENTRALE\nAREA DIDATTICA\nUFFICIO CARRIERE STUDENTI\nPROROGA SCADENZE DEL BANDO DI AMMISSIONE PER GLI ANNI SUCCESSIVI AL\nPRIMO DEI CORSI DI LAUREA MAGISTRALE A CICLO UNICO IN MEDICINA E\nVisto il Bando di Ammissione approvato\n(Bando pubblicato all’Albo ufficiale)\n", KindNotice, ""},
		{"a keyword deeper than the 12th line is body text, not a heading", "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\nk\nl\nBando di ammissione (punto 2.3) in applicazione dell’art. 6\n", KindUnknown, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := ReadHeading(tc.text)
			if h.Type != tc.kind || h.AcademicYear != tc.ay {
				t.Errorf("got type=%q year=%q (compact %q); want %q %q", h.Type, h.AcademicYear, h.Compact, tc.kind, tc.ay)
			}
		})
	}
}

func TestCountTypes(t *testing.T) {
	c, _ := New(policy())
	r := Result{Action: ActionIngest, Class: ClassCurrentCall, Kind: KindCall, Reason: "test"}
	checks := []ParsedCheck{
		c.CheckParsed(r, "BANDO DI AMMISSIONE\nANNO ACCADEMICO 2026/27\n\nIl presente bando disciplina le modalità di ammissione degli studenti ai corsi di studio, con la domanda da presentare entro il termine previsto per la selezione.\n"),
		c.CheckParsed(r, "Informazioni generali sul corso\n"),
		c.CheckParsed(r, "Istruzioni per i candidati\n"),
		c.CheckParsed(r, "Bando per l'anno 2026 a.a. 2026/27\n"),
	}
	got := CountTypes(checks)
	if got.Total != 4 || got.Unknown != 1 || got.ByType[KindNotice] != 1 || got.ByType[KindCall] != 2 || got.NeedsReview != 1 || got.DeadlinesBlocked != 3 {
		t.Errorf("got %+v", got)
	}
}
