# Test fixtures for internal/ingest/pdftext

Plain-text **excerpts** produced by `pdftotext` (poppler 26.11.0) from public University of Padua
documents, retrieved 2026-12-09. The PDFs themselves are not committed (their licence terms are not
stated); only the extracted text of the pages needed to pin the extraction decision.

| Fixture | Source | Page / part |
|---|---|---|
| `summary_bando_2026-27.{layout,raw,default}.txt` | Bando Borse di Studio 2026/27 (Italian), https://wwwassets.unipd.it/sites/default/files/2026-07/Bando%20Borse%20Studio%202026-27.pdf | pdf page 2, "RIEPILOGO SCADENZE" |
| `summary_bando_2025-26.{...}.txt` | Bando 2025/26 (Italian), Wayback snapshot https://web.archive.org/web/20250809235646/https://www.unipd.it/node/119886 | pdf page 2 |
| `summary_contribuzione_2026-27.{...}.txt` | Bando contribuzione studentesca ed esoneri 2026/27, https://wwwassets.unipd.it/sites/default/files/2026-07/1.Bando%20ContribuzioneEsoneri%202026-27.pdf | pdf page 2 |
| `grid_bando_2026-27_p13.{layout,default}.txt` | Bando 2026/27 | pdf page 13, scholarship amount table |
| `body_bando_{2026-27,2025-26}.default.txt` | the two scholarship bandi | art. 3, the "STRUMENTI DI VERIFICA" paragraph, and the graduatorie paragraphs of art. 11, default mode, for the table cross-check (the 2025/26 one contains the stale year "30 settembre 2024") |
| `raw_lost_spaces_sample.txt` | contribution bando | a few lines of `-raw` output with the spaces lost |

How they were made: `pdftotext [-layout|-raw] -f 2 -l 2 <pdf> out.txt` for the summary pages (the files keep pdftotext's trailing form feed; the tests strip it), `-f 13 -l 13` for the amount table. The body excerpts are the quoted paragraphs copied from `pdftotext <pdf>` output. To re-run the whole comparison on the PDFs, use `go run ./cmd/pdfcompare -pdf <file> -doc <doc>` (docs/eval/PDF_TEXT_EXTRACTION.md).
