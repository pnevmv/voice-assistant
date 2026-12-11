-- +goose Up
-- The ingestion pipeline (ADR-0016): what a run must remember about a version so that
-- extraction can run later, after a reviewer has settled the year.
ALTER TABLE document_versions
    ADD COLUMN deadlines_blockers text[] NOT NULL DEFAULT '{}',
    ADD COLUMN deadlines_error    text;
COMMENT ON COLUMN document_versions.deadlines_blockers IS 'why deadlines are not extracted from this version, other than the trust in its year (not a call, not Italian, not the current year); empty = extract once the year is trusted';
COMMENT ON COLUMN document_versions.deadlines_error IS 'the error of the last failed extraction';

-- link texts of a document (the words of the links that point to it): the notice-to-call linking needs them
ALTER TABLE documents ADD COLUMN link_texts text[] NOT NULL DEFAULT '{}';
COMMENT ON COLUMN documents.link_texts IS 'the text of the links that point to this document, as seen by the crawler';

-- +goose Down
ALTER TABLE documents DROP COLUMN link_texts;
ALTER TABLE document_versions DROP COLUMN deadlines_error, DROP COLUMN deadlines_blockers;
