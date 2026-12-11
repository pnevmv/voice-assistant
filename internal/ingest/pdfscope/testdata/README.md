# Test fixtures for internal/ingest/pdfscope

Plain-text excerpts produced by `pdftotext` (poppler 26.11.0) from a public University of Padua
document, retrieved 2026-12-10. The PDF itself is not committed (its licence terms are not stated);
only the extracted text needed to pin the behaviour.

| Fixture | Source | Part |
|---|---|---|
| `rent_bando_2026.p1.{default,layout}.txt` | Bando per l'assegnazione di contributi per le spese di locazione abitativa, 2026, https://wwwassets.unipd.it/sites/default/files/2026-07/1.BandoLocazione_2026ok.pdf | pdf page 1, both modes. **The title is letter-spaced** (`B AND O P E R L ’ A SS EG N A ZIONE ...`) and the year is a calendar year ("PER L’ANNO 2026"), while the students must be enrolled in a.a. 2025/26 |
| `rent_bando_2026.art2.default.txt` | same | the start of Art. 2: the application deadline, 24 agosto 2026 |

Checked by hand on 2026-12-10: the call is for calendar year 2026 (rent January to September 2026) for students enrolled in a.a. 2025/26; applications closed on 24 August 2026.

## Amending notices (ADR-0014, decision 8)

Page 1 of real documents, `pdftotext` default mode, retrieved 2026-12-10 (text excerpts only). Link texts and linking pages are in `amend_test.go`.

| Fixture | Source (under https://wwwassets.unipd.it/sites/default/files/) | Why |
|---|---|---|
| `amend_proroga_medicina.p1.txt` | `2026-09/2026_Proroga_scadenze_Medicina_anni.pdf` | An extension of the Medicina "anni successivi" bando: the pre-immatricolazione deadline moves from 11 to 17 September 2026. Cites a decree and repertory numbers (`2584/2026`, `119472`, `3443/2026`, `120590`) that its target does **not** contain. The heading states no year |
| `amend_target_bando_medicina.p1.txt` | `.../2026_Bando_L_MedicinaChirurgia_AnniSuccessivi_web.pdf` | The call it amends. Its title block is cut at a blank line before the course names |
| `amend_decoy_bando_odontoiatria.p1.txt` | `.../2026_Bando_L_Odontoiatria_AnniSuccessivi_web.pdf` | The sibling call on the same page, same opening title and link-text prefix: only the course name tells it from the Medicina call |
| `amend_proroga_accessolibero.p1.txt` | `.../2026_Proroga_accessolibero.pdf` | An extension that applies to "alcuni corsi ad accesso libero", linked from 7 pages (plus an identical copy `_0.pdf` linked from another). **Says "Preimmatricolazione: fino al 30 ottobre 2025"** in a 2026/27 notice, a year typo |
| `amend_libero_avviso_{0..3}.p1.txt` | `.../2026_Avviso_L_{Agraria-liberi,ScienzePoliticheLiberi,Giurisprudenza,STE}_0.pdf` | Calls with free access, each on one of the pages that link the multi-course notice |

`amend_proroga_accessolibero.dates.txt`: the date-bearing lines of the same multi-course notice (first page, and two lines of its later pages), five dates in all: the TOLC date 22 ottobre 2026, the typo `30 ottobre 2025` twice, and `30 ottobre 2026` twice. Pins the proportional hold: two of five outside the window of 2026/27 hold those two rows only.
