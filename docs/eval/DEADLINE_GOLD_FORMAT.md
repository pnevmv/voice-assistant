# Gold format for deadline extraction

Hand-written truth for the deadlines of ONE document, used to score an extraction run
(`cmd/extractscore`, `internal/deadlines/score`). One file per document in
`eval/golden/deadlines/`, named after the document. Written by a person, never by the model
that is being scored.

```json
{
  "version": 1,
  "document": {
    "id": "medicina-anni-successivi-2026",
    "source_url": "https://wwwassets.unipd.it/sites/default/files/2026-06/...pdf",
    "academic_year": "2026/27",
    "amending": false,
    "note": "optional"
  },
  "deadlines": [
    {
      "event_key": "preenrolment",
      "applies_to": "later_years",
      "starts_on": "2026-09-01",
      "ends_on": "2026-09-11",
      "time_of_day": "15:00",
      "quote": "nel periodo 1 settembre (ore 12:00) – 11 settembre 2026 (ore 15:00)"
    }
  ]
}
```

- **The list is exhaustive for the vocabulary.** It holds EVERY deadline the document states
  that has an event in `deadlines.Events`. A served row that matches nothing in it is counted
  as a precision error, so a missing gold row makes a correct extraction look wrong.
- `event_key` and `applies_to` come from the vocabulary (`internal/deadlines/vocab.go`);
  the file is refused otherwise. `applies_to` is `all` when the document makes no distinction.
- Dates are ISO. A cut-off has only `ends_on`; one day has `starts_on` equal to `ends_on` (or
  empty: both spellings are NOT interchangeable, write what the extractor is told to
  produce: a single day has both equal); a period has both.
- `time_of_day` is the time of `ends_on` (HH:MM), only for a day or a cut-off; leave it out
  when the document gives none or for a period. It is scored only when present.
- `quote` is copied from the text, verbatim. The command refuses a gold file whose quote is
  not found in the text it is run on (after the shared normalisation), so a typo in the gold
  cannot be counted as a model error. `-pdf` reads the PDF with the per-page policy of
  `internal/ingest/pdftext`, the same text the pipeline sees.
- Two rows of one event and audience are different rows if their dates differ (three
  enrolment windows after three rankings are three rows).
- Unknown fields are an error.

## What is scored
Only the rows that would be SERVED (valid, not held by the plausibility window). Per
`event_key` and overall: precision (exact / served), recall (exact / gold), and a list of
errors:

| error | meaning |
|---|---|
| wrong date | the gold event and audience, other dates: the costliest error |
| mislabelled | the dates of a gold row under another event or audience |
| spurious | matches no gold row |
| missed | a gold row no served row matches exactly |
| time | the right row with a different `time_of_day` |

Rows that failed a check or were held are reported as "not served" and not scored: they
never reach a user. The repair and failure counts of the run are printed too.

```
go run ./cmd/extractscore -gold eval/golden/deadlines/<doc>.json -pdf data/pdfcache/<id>.pdf -runs 3
go run ./cmd/extractscore -gold ... -txt <text file> -model extract_gpt54mini
```
