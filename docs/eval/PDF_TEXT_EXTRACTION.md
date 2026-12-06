# PDF text extraction: which `pdftotext` mode, per page

**Decision (2026-12-10):** there is no single best mode. Choose per page (`pdftext.Choose`): **layout** for tables of numbers, **default** otherwise, **raw** only for a page whose default text separates labels from dates *and* whose raw text is clean. This is implemented in `internal/ingest/pdftext`, pinned by fixture tests, and reproducible with `cmd/pdfcompare`.

## Why this matters

A deadline is served only if its `source_quote` occurs verbatim in the extracted text and contains the date (ADR-0004, `deadlines.Validate`). The extraction mode therefore decides whether a date can be served at all, and, worse, whether a quote that passes the check pairs the right label with the right date. The roadmap (M2) asked to compare `pdftotext -layout`, `-raw` and the default mode on the table pages of the real bando, notably "RIEPILOGO SCADENZE", and to cross-check the table dates against the running text.

## Method

- **Documents** (public University of Padua PDFs, 19/19/16 pages): the scholarship bando 2026/27; the 2025/26 bando (Wayback snapshot, the original is no longer online); the contribution bando 2026/27. All three have a "RIEPILOGO SCADENZE" summary on page 2. Tool: poppler `pdftotext` 26.11.0.
- **Rows.** For each summary page the rows were written down by hand, as a human reads the page: the shortest quote that carries the event and its date, and the date (`summary_rows.json`, 6 + 6 + 5 rows). A row **passes** a mode if its quote is found verbatim in that mode's text of the page (`textnorm.QuoteInText`) and `deadlines.Validate` accepts it with the row's date. A month-only row ("entro marzo 2027") has no complete date and is never servable.
- **Running text.** The 7 verified quotes of the golden set that come from these PDFs, checked per mode over the whole document; and a count of *run-together words* (25+ letters, e.g. `attuazionedelDirittoallostudiouniversitario…`), the signature of lost spaces.
- **Tables of numbers.** The amount and credit tables of the scholarship bando, judged by whether one table row stays on one line.
- **Cross-check.** Each table date is looked for next to the same event in the running text of the other pages.

Reproduce: `go run ./cmd/pdfcompare -pdf <file> -doc bando-2026-27 -golden eval/golden/golden.jsonl`. The decisive cases are frozen as tests (`matrix_test.go`) on small text fixtures; the PDFs are not committed (licence terms are not stated).

## Results

### 1. The summary page, row by row

`+` = contiguous quote that passes `Validate`; `c` = contiguous but not servable (month only); `-` = no contiguous quote.

| Row | layout | raw | default |
|---|---|---|---|
| **Bando 2026/27** RdA, DSU/ISEE, first instalment (30 Sept) | - - - | + + + | + + + |
| provisional / final rankings (15 Oct, 25 Nov) | - - | + + | + + |
| additional rankings ("entro marzo 2027") | - | c | c |
| **Bando 2025/26** RdA, DSU/ISEE, first instalment | - - - | + + + | + + + |
| provisional / final rankings (15 Oct, 18 Nov 2025) | - - | + + | **- -** |
| additional rankings ("marzo 2026") | - | c | c |
| **Contribution 2026/27** 1st, 2nd, 3rd instalment, RdA 30 Nov | - - - - | + + + + | + + + + |
| footnote "borsa di studio regionale … 30 settembre 2026" | + | + | + |

What the modes do on these pages:

- **layout** interleaves the columns line by line (`Uniweb entro il   richiedi l'ISEE entro il`), so no box is contiguous. The dates of side-by-side boxes end up on one line (`15 ottobre 2025   18 novembre 2025`), which leaves the pairing to position.
- **default** keeps each box together in the 2026/27 pages, but on the 2025/26 page it emits `PROVVISORIE`, `DEFINITIVE`, then `15 ottobre 2025`, `18 novembre 2025`: labels and dates in separate blocks. The same layout of the same table comes out differently from one edition to the next, so the default mode cannot simply be trusted for card layouts.
- **raw** keeps each box as authored in all three pages.

### 2. Running text: raw is unsafe

| | layout | raw | default |
|---|---|---|---|
| run-together words, bando 2026/27 / 2025/26 / contribution | 0 / 0 / 0 | **60 / 65 / 47** | 0 / 0 / 0 |
| golden quotes reproduced (7) | 7 | **4** (loses `sch-deadline-001`, `trap-year-002`, `pay-method-001`) | 7 |

Raw silently drops the spaces on many lines, e.g. `www.unipd.it/pago-pa,eaccessibiledirettamentedall'areariservatadiUniweb,seguendoilpercorso…`. A quote from such a line can never be verified, and a corrupted line may even be verified only in its corrupted form. The summary pages happened to come out clean in raw, which is why raw alone looks good on the one page the roadmap asked about.

### 3. Tables of numbers

In **layout** a table row stays on one line (`Fuori sede  8.246,00 Euro  7.171,11 Euro  3.585,50 Euro`). In the **default** mode the status column and the amount columns come out as separate blocks (`Fuori sede / Pendolare / In sede`, then `8.246,00 / 4.819,00 / 3.323,00 …`), so a row cannot be quoted whole and the pairing depends on position. This applies to the amount tables (pages 13-15), the credit tables (9-11) and the contribution tables (4, 8, 9, 14).

### 4. Cross-check of the summary against the running text

Every table date is confirmed by the running text in both scholarship bandi (3 × 30 Sept from art. 3; 15 Oct and 25 Nov / 18 Nov from art. 11; the additional rankings as "Indicativamente entro il mese di marzo"). Two findings:

- **A stale year in the 2025/26 source.** Under "STRUMENTI DI VERIFICA" the 2025/26 bando says the RdA can be modified "entro il 30 settembre **2024**" (the 2026/27 bando says 2026 in the same sentence). Art. 3 and the table say 30 September 2025. The quote and the date would both pass `Validate`, so only the cross-check catches it (`Finding.Earlier`). Anything extracted from that sentence needs human review, and the golden set should not treat it as the 2025/26 RdA deadline.
- **Approximate rows.** The additional-rankings row gives only a month and the text calls it indicative. It is never a servable deadline; keep it as text.

## The policy

`pdftext.Choose` looks at the text of each page, not at the document:

1. **Table page** (two or more layout lines with at least three cells, two of them numbers that are not dates) → **layout**.
2. Otherwise → **default**.
3. If the default text has **ambiguous dates** (date-only lines in a row, or a line made only of dates) and the raw text has no lost spaces and no ambiguity → **raw** for that page. In the reference documents this fires once: page 2 of the 2025/26 bando.
4. A text with run-together words is replaced by a candidate with fewer. What cannot be fixed is reported in `Page.Suspicious` / `Page.Ambiguous` for review.

On the three documents this selects layout for 6 / 6 / 4 pages (exactly the table pages), raw for one page, and default for the rest. All rows with a complete date are servable from the chosen text, and all 7 golden quotes survive.

## Limits

- Three documents from one producer (Word exported to PDF). The thresholds (25 letters for run-together words, two grid rows, the date-row share) were set on them. Re-run `cmd/pdfcompare` when a new document family appears (an Avviso, a FAQ PDF).
- No OCR: a scanned PDF yields no text and is out of scope (backlog).
- `Ambiguous` and `Suspicious` are heuristics for review, not proof. A page chosen as default can still pair a label and a date wrongly in ways these signals do not see; that is why the cross-check and the human review state stay in the deadline pipeline.
- The extracted text depends on the poppler version and on this policy. When the parser stores a version it should record both (a parser version in `document_versions`), because a change in either changes `content_hash` and the quotes' verifiability, which forces a re-index.
