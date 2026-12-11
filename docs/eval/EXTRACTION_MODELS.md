# Which model for the `extract` alias? (2026-12-11, first look)

**Status: not decided.** This compares the models on the 2026 Medicina "anni successivi" call (12 pages, 21,932 prompt tokens) and its Proroga (1 page), three runs each, with `cmd/extract -runs 3 -summary`. There is no gold yet, so the numbers below measure **stability and how often the pipeline had to correct or refuse the model**, not accuracy. Accuracy needs the hand-written gold (`docs/eval/DEADLINE_GOLD_FORMAT.md`, `cmd/extractscore`); then rerun this table with `-gold`.

The aliases `extract_gpt54mini`, `extract_gpt51` and `extract_gpt41` are in `config/gateway.extract-compare.yaml` (run the gateway with `GATEWAY_CONFIG_FILE=config/gateway.extract-compare.yaml`).

Deployments found on the Azure resource (by calling guessed names; the catalogue is not listable with this key): `gpt-5.4-nano-smirnov` (the current `extract`), `gpt-5.4-mini`, `gpt-5.1`, `gpt-4.1`. `gpt-5`, `gpt-5.2`, `gpt-5.4`, `gpt-4o`, `o3`, `o4-mini` and others do not exist on it. Prices of the three others were not found in the retail price API, so their cost is not reported (nano: $0.0026–0.0049 per call run, $0.0005–0.0006 per Proroga run, from the configured prices; extraction cost is negligible whichever model is chosen).

## Proroga (3 rows: new pre-enrolment date, confirmed test date, a date written "21 del settembre")

| model | repairs needed in 3 runs | rows served | runs that differ from run 1 |
|---|---|---|---|
| gpt-5.4-nano | extension-as-window 1, date_text tidied 2 | 2, 2, 2 | 1 of 2 (different date sets) |
| gpt-5.4-mini | extension-as-window 3, date_text tidied 2 | 2, 2, 2 | 1 of 2 |
| gpt-5.1 | none | 2, 2, 2 | 0 of 2 |
| gpt-4.1 | none | 2, 2, 2 | 0 of 2 |

The third row ("21 del settembre 2026") fails `DateInQuote` for every model, as it should (`datex` cannot read it).

## Call (valid rows served in each of 3 runs; candidates; failed checks)

| model | valid rows | differs from run 1 (rows) | repairs | failed checks (3 runs) |
|---|---|---|---|---|
| gpt-5.4-nano | 8, 9, 9 | 7, 7 | 6 | 4 date-not-in-quote, 1 quote-not-verbatim |
| gpt-5.4-mini | 12, 7, 10 | 7, 8 | 7 | 6 date-not-in-quote, 3 quote-not-verbatim |
| gpt-5.1 | 11, 10, 12 | 11, 13 | 3 | 5 date-not-in-quote, 1 quote-not-verbatim |
| gpt-4.1 | 9, 10, 12 | 5, 9 | 8 | 6 date-not-in-quote, 1 quote-not-verbatim |

## What this says, and does not
- **Every model returns a different set of rows from one run to the next on the long call** (5 to 13 rows differ from run 1). Recall on a long document therefore depends on the run. Windows, a second pass or taking the union of runs are options to test with the gold, not to guess.
- On the short notice, **gpt-5.1 and gpt-4.1 were the only models that never needed a repair and never differed between runs**; nano and mini read the extension as a window in some or all runs (the repair catches it).
- gpt-5.1 needed the fewest repairs on the call (3) and served the most rows on average, but also takes the longest (16–18 s against 10–15 s) and returns the most candidates; more rows is not more correct.
- "Failed checks" are rows the pipeline refused because the dates are not in the quote (invented or unreadable), which is the validator doing its job; a model that invents less is better, but the tables cannot tell an invented date from one `datex` cannot read ("30 settembre del 2027").
- Not measured: wrong labels (a real date under the wrong `event_key`), which pass every check. Only the gold shows them.
