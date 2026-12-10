# Test fixtures for internal/ingest/pdfscope

Plain-text excerpts produced by `pdftotext` (poppler 26.11.0) from a public University of Padua
document, retrieved 2026-12-10. The PDF itself is not committed (its licence terms are not stated);
only the extracted text needed to pin the behaviour.

| Fixture | Source | Part |
|---|---|---|
| `rent_bando_2026.p1.{default,layout}.txt` | Bando per l'assegnazione di contributi per le spese di locazione abitativa, 2026, https://wwwassets.unipd.it/sites/default/files/2026-07/1.BandoLocazione_2026ok.pdf | pdf page 1, both modes. **The title is letter-spaced** (`B AND O P E R L ’ A SS EG N A ZIONE ...`) and the year is a calendar year ("PER L’ANNO 2026"), while the students must be enrolled in a.a. 2025/26 |
| `rent_bando_2026.art2.default.txt` | same | the start of Art. 2: the application deadline, 24 agosto 2026 |

Checked by hand on 2026-12-10: the call is for calendar year 2026 (rent January to September 2026) for students enrolled in a.a. 2025/26; applications closed on 24 August 2026.
