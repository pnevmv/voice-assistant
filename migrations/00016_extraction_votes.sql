-- +goose Up
-- ADR-0015, decision 7: a deadline is kept only if a majority of the extraction runs of its
-- version found it; the vote is recorded with the row.
ALTER TABLE deadlines
    ADD COLUMN extraction_votes smallint NOT NULL DEFAULT 1,
    ADD COLUMN extraction_runs  smallint NOT NULL DEFAULT 1,
    ADD CONSTRAINT deadlines_votes_valid CHECK (extraction_runs >= 1 AND extraction_votes BETWEEN 0 AND extraction_runs);
COMMENT ON COLUMN deadlines.extraction_votes IS 'in how many of the extraction runs of the version this row was found (and valid); 0 for a row that failed validation';
COMMENT ON COLUMN deadlines.extraction_runs IS 'how many times the version was extracted; a served row was found in a majority of them';

-- +goose Down
ALTER TABLE deadlines DROP CONSTRAINT deadlines_votes_valid, DROP COLUMN extraction_runs, DROP COLUMN extraction_votes;
