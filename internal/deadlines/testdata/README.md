# Fixtures of internal/deadlines

Text excerpts of real documents (pdftotext, default mode, retrieved 2026-12-10); no PDFs are committed.

| Fixture | Source (under https://wwwassets.unipd.it/sites/default/files/) | Why |
|---|---|---|
| `medicina_anni_successivi_2026.excerpt.txt` | `2026-06/2026_Bando_L_MedicinaChirurgia_AnniSuccessivi_web.pdf` (the call that the 2026 Proroga amends) | The pre-immatricolazione **period** "1 settembre (ore 12:00) – 11 settembre 2026 (ore 15:00)": the start has no year (it takes the end's) and both ends carry a time; and the test date "25 settembre 2026 alle ore 11:00" |

The Proroga it pairs with is `../../ingest/pdfscope/testdata/amend_proroga_medicina.p1.txt`: "il termine per effettuare la preimmatricolazione ... è prorogato dall'11 settembre 2026 al 17 settembre 2026", which turns the period's end from 11 to 17 September.
