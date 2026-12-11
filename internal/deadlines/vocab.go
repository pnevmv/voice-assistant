package deadlines

import (
	"sort"
	"strings"
)

// The controlled vocabulary of deadline events (ADR-0004, ADR-0015).
//
// event_key says WHAT happens, not in what form the date is written: "application" is
// the application window or its cut-off, whether the call says "dal 1 al 30 settembre"
// or "entro il 30 settembre". This matters because a Proroga that moves a cut-off must
// match the row of the call that gave a window, and supersession matches rows by
// (event_key, applies_to) (ADR-0014, decision 8). The form of the date is in
// starts_on / ends_on.
//
// The list was drawn from the 2026/27 calls on 2026-12-10 (726 date-bearing lines of
// the Italian calls, and the scholarship and fee documents): the events below are the
// ones that students ask about and that calls state with a date. Everything else a call
// dates (a decree "del 24 giugno 1998", "certificates obtained from 1 September 2023",
// the day a rule changed) is NOT a deadline and is not extracted. An event that is not
// listed is dropped and counted, never invented: extending the vocabulary is a code
// change, made when the dropped count shows a real gap.

// Event is one entry of the vocabulary.
type Event struct {
	Key   string
	Label string // what a student would call it, in Italian: shown to the extractor
	Hint  string // how the documents phrase it, and what it is not
}

// Events is the vocabulary, in the order it is shown to the extractor.
var Events = []Event{
	{"application", "domanda di ammissione / candidatura", `submitting the application to the selection or admission procedure: "inviare la domanda ... entro il", "la domanda deve essere presentata dal ... al", the apply.unipd.it window. NOT the enrolment`},
	{"document_submission", "invio dei documenti", `uploading or sending documents the university asks for, including missing documents: "documenti entro il", "documenti mancanti entro e non oltre il"`},
	{"requirement_deadline", "requisito da conseguire entro", `a requirement that must be met by a date: the access qualification, the B2 language certificate "da conseguire entro il". The date by which the student must HAVE it, not when it was issued`},
	{"test", "prova di ammissione / test", `a date or period of the entrance test (TOLC, CENT-S, written test, interview) and its sessions, including the recovery session`},
	{"test_results_deadline", "caricamento dei risultati del test", `the date by which test results must be loaded or recognised: "i risultati del test TOLC devono essere caricati entro il"`},
	{"test_info_publication", "pubblicazione delle informazioni sulla prova", `when the university publishes the information for taking the test (convocation, time, room) or the list of candidates admitted to the test: "viene pubblicato un documento contenente le informazioni necessarie per la partecipazione al test", "la lista dei candidati ammissibili". NOT a ranking`},
	{"ranking_publication", "pubblicazione della graduatoria", `when a RANKING (graduatoria) of the results is published: "la graduatoria sarà pubblicata ... a partire dal". The first ranking of a call. Not a list of admissible candidates and not test information`},
	{"ranking_additional", "scorrimenti", `additional or later rankings and "scorrimenti" after the first ranking`},
	{"preenrolment", "preimmatricolazione", `pre-enrolment on Uniweb ("preimmatricolarsi ... entro il")`},
	{"enrolment", "immatricolazione / iscrizione", `enrolment ("immatricolazione", "iscrizione al primo anno", renewal for later years), the window or its cut-off, including payment of the first instalment when the document ties it to enrolment`},
	{"course_change", "cambio corso", `application to change course ("domanda di cambio corso")`},
	{"transfer_in", "trasferimento in ingresso", `application to transfer in from another university`},
	{"evaluation_request", "domanda di valutazione", `the "domanda di valutazione" of a prior career or title for admission to a later year`},
	{"fee_benefits_request", "richiesta di agevolazioni sulla contribuzione", `the request for fee reductions or exemptions on Uniweb ("Richiesta di Agevolazioni ... entro il")`},
	{"isee_dsu", "DSU / ISEE", `the date by which the DSU must be filed or the ISEE obtained for fee reductions`},
	{"fee_installment_1", "1ª rata", `payment of the first instalment of the university fees`},
	{"fee_installment_2", "2ª rata", `payment of the second instalment`},
	{"fee_installment_3", "3ª rata", `payment of the third instalment`},
	{"fee_ranking_provisional", "graduatoria provvisoria agevolazioni", `provisional ranking of fee benefits`},
	{"fee_ranking_final", "graduatoria definitiva agevolazioni", `final ranking of fee benefits`},
	{"fee_ranking_additional", "graduatorie aggiuntive agevolazioni", `additional rankings and "scorrimenti" of fee benefits`},
	{"scholarship_application", "domanda di borsa di studio regionale", `application for the regional scholarship`},
	{"scholarship_ranking_provisional", "graduatoria provvisoria borsa", `provisional ranking of the regional scholarship`},
	{"scholarship_ranking_final", "graduatoria definitiva borsa", `final ranking of the regional scholarship`},
	{"scholarship_ranking_additional", "graduatorie aggiuntive borsa", `additional rankings of the regional scholarship`},
	{"rent_contribution_application", "bando locazione (affitto)", `application for the rent contribution (bando di locazione)`},
}

// Audience is who a deadline applies to.
type Audience struct {
	Key  string
	Hint string
}

// Audiences is the vocabulary of applies_to. A deadline that holds for everybody, or
// whose document does not distinguish, is "all": never guess an audience the document
// does not state.
var Audiences = []Audience{
	{"all", "everybody the document addresses, or no distinction is made"},
	{"first_year", `students enrolling in the first year ("matricole", "primo anno", "immatricolazione")`},
	{"later_years", `students already enrolled, applying for or renewing a later year ("anni successivi al primo")`},
	{"italian_title", `candidates whose qualification was obtained in Italy ("titolo conseguito in Italia")`},
	{"foreign_title", `candidates whose qualification was obtained abroad ("titolo conseguito all'estero")`},
	{"non_eu_abroad", `non-EU candidates residing abroad who need a visa ("studenti non UE residenti all'estero")`},
}

// EventKeys returns the keys of the vocabulary, sorted.
func EventKeys() []string {
	out := make([]string, len(Events))
	for i, e := range Events {
		out[i] = e.Key
	}
	sort.Strings(out)
	return out
}

// AudienceKeys returns the keys of the audience vocabulary, sorted.
func AudienceKeys() []string {
	out := make([]string, len(Audiences))
	for i, a := range Audiences {
		out[i] = a.Key
	}
	sort.Strings(out)
	return out
}

// KnownEvent reports whether key is in the vocabulary (exact match).
func KnownEvent(key string) bool {
	for _, e := range Events {
		if e.Key == key {
			return true
		}
	}
	return false
}

// KnownAudience reports whether key is in the audience vocabulary (exact match).
func KnownAudience(key string) bool {
	for _, a := range Audiences {
		if a.Key == key {
			return true
		}
	}
	return false
}

// EventLabel returns the Italian label of a key, or "" if unknown.
func EventLabel(key string) string {
	for _, e := range Events {
		if e.Key == key {
			return e.Label
		}
	}
	return ""
}

// describe renders the vocabulary for the extraction prompt.
func describe() string {
	var b strings.Builder
	b.WriteString("event_key (what the date is):\n")
	for _, e := range Events {
		b.WriteString("- " + e.Key + ": " + e.Label + ". " + e.Hint + "\n")
	}
	b.WriteString("\napplies_to (who it concerns):\n")
	for _, a := range Audiences {
		b.WriteString("- " + a.Key + ": " + a.Hint + "\n")
	}
	return b.String()
}
