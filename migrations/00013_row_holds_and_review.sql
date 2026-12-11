-- +goose Up
-- ADR-0014, decisions 7 and 8 (continued): proportional holds and the review log.
--
-- Row holds. When a MINORITY of a version's dates fall outside the plausible window (one
-- typo in a notice), only those rows are held: deadlines.hold_reason. The rest of the
-- document is served, each row with the warning "this document contains an inconsistent
-- date" for as long as a held row of the version is unreviewed. When most dates are
-- outside the window the whole version is held (document_versions.deadline_hold).
--
-- Review. A person decides what the pipeline could not: a year of medium confidence or in
-- conflict, a version or row that is held, an amendment link that is not certain. Each
-- decision is logged (who, when, why, what it replaced) and applied to the row it is
-- about, so servable_deadlines and resolved_amendments respect it without knowing about
-- the log.
ALTER TABLE deadlines
    ADD COLUMN hold_reason text;
COMMENT ON COLUMN deadlines.hold_reason IS 'why this single row is withheld (a date outside the window of its year); NULL = none. A reviewer''s approval clears it';

ALTER TABLE document_versions
    ADD COLUMN year_review_status text NOT NULL DEFAULT 'unreviewed'
        CHECK (year_review_status IN ('unreviewed', 'approved', 'rejected')),
    ADD COLUMN year_evidence jsonb;
COMMENT ON COLUMN document_versions.year_review_status IS 'a reviewer''s decision about academic_year: approved serves a medium-confidence year; rejected withholds even a high one';
COMMENT ON COLUMN document_versions.year_evidence IS 'every signal seen for the year (source, year, strong, the quoted text), for the reviewer';

CREATE TABLE review_decisions (
    id             bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    subject_kind   text   NOT NULL CHECK (subject_kind IN ('version', 'amendment', 'deadline')),
    subject_id     bigint NOT NULL,
    decision       text   NOT NULL CHECK (decision IN ('approve', 'reject', 'override')),
    override_value text,                       -- override only: the academic year, or the id of the amended document
    reason         text   NOT NULL CHECK (btrim(reason) <> ''),
    previous       jsonb  NOT NULL,            -- the fields the decision changed, as they were
    reviewer       text   NOT NULL CHECK (btrim(reviewer) <> ''),
    decided_at     timestamptz NOT NULL DEFAULT now(),
    CHECK ((decision = 'override') = (override_value IS NOT NULL))
);
CREATE INDEX review_decisions_subject_idx ON review_decisions (subject_kind, subject_id);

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
DROP TABLE review_decisions;
ALTER TABLE document_versions DROP COLUMN year_evidence, DROP COLUMN year_review_status;
ALTER TABLE deadlines DROP COLUMN hold_reason;
CREATE VIEW servable_deadlines AS
SELECT d.*,
       (SELECT n.id
          FROM deadlines n
         WHERE n.supersedes_id = d.id
           AND n.is_current AND n.quote_verified AND n.date_in_quote AND n.review_status <> 'rejected'
         ORDER BY n.extracted_at DESC, n.id DESC
         LIMIT 1) AS superseded_by_id
FROM deadlines d
WHERE d.is_current
  AND d.quote_verified
  AND d.date_in_quote
  AND d.review_status <> 'rejected'
  AND EXISTS (SELECT 1
                FROM document_versions v
               WHERE v.id = d.version_id
                 AND v.year_confidence = 'high'
                 AND v.deadline_hold IS NULL);
