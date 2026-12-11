-- +goose Up
-- ADR-0014, decision 11: a date written without a year may be served when the year can be
-- inferred from the document's own context. Such a row says so, and is served with a warning.
ALTER TABLE deadlines
    ADD COLUMN year_inferred boolean NOT NULL DEFAULT false,
    ADD COLUMN inferred_from text[]  NOT NULL DEFAULT '{}',
    ADD CONSTRAINT deadlines_inferred_has_source CHECK (year_inferred = (cardinality(inferred_from) > 0));
COMMENT ON COLUMN deadlines.year_inferred IS 'the year of the date is not written next to it in the quote: it was inferred from the context named in inferred_from';
COMMENT ON COLUMN deadlines.inferred_from IS 'the signals that gave the year: nearest_year, publication, period_order';

-- the view exposes the new columns (d.*) : rebuild it with the same definition as migration 13
DROP VIEW servable_deadlines;
CREATE VIEW servable_deadlines AS
SELECT d.*,
       (SELECT n.id
          FROM deadlines n
         WHERE n.supersedes_id = d.id
           AND n.is_current AND n.quote_verified AND n.date_in_quote
           AND n.review_status <> 'rejected' AND n.hold_reason IS NULL
         ORDER BY n.extracted_at DESC, n.id DESC
         LIMIT 1) AS superseded_by_id,
       EXISTS (SELECT 1
                 FROM deadlines h
                WHERE h.version_id = d.version_id
                  AND h.hold_reason IS NOT NULL
                  AND h.review_status = 'unreviewed') AS inconsistent_document
FROM deadlines d
WHERE d.is_current
  AND d.quote_verified
  AND d.date_in_quote
  AND d.review_status <> 'rejected'
  AND d.hold_reason IS NULL
  AND EXISTS (SELECT 1
                FROM document_versions v
               WHERE v.id = d.version_id
                 AND v.academic_year IS NOT NULL
                 AND v.deadline_hold IS NULL
                 AND ((v.year_confidence = 'high' AND v.year_review_status <> 'rejected')
                      OR v.year_review_status = 'approved'));

-- +goose Down
DROP VIEW servable_deadlines;
ALTER TABLE deadlines DROP CONSTRAINT deadlines_inferred_has_source, DROP COLUMN inferred_from, DROP COLUMN year_inferred;
CREATE VIEW servable_deadlines AS
SELECT d.*,
       (SELECT n.id
          FROM deadlines n
         WHERE n.supersedes_id = d.id
           AND n.is_current AND n.quote_verified AND n.date_in_quote
           AND n.review_status <> 'rejected' AND n.hold_reason IS NULL
         ORDER BY n.extracted_at DESC, n.id DESC
         LIMIT 1) AS superseded_by_id,
       EXISTS (SELECT 1
                 FROM deadlines h
                WHERE h.version_id = d.version_id
                  AND h.hold_reason IS NOT NULL
                  AND h.review_status = 'unreviewed') AS inconsistent_document
FROM deadlines d
WHERE d.is_current
  AND d.quote_verified
  AND d.date_in_quote
  AND d.review_status <> 'rejected'
  AND d.hold_reason IS NULL
  AND EXISTS (SELECT 1
                FROM document_versions v
               WHERE v.id = d.version_id
                 AND v.academic_year IS NOT NULL
                 AND v.deadline_hold IS NULL
                 AND ((v.year_confidence = 'high' AND v.year_review_status <> 'rejected')
                      OR v.year_review_status = 'approved'));
