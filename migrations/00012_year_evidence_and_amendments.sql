-- +goose Up
-- ADR-0014, decisions 7 and 8.
--
-- (7) Year evidence. A document's academic year is stored with the signals it rests on and
-- a confidence. Deadlines are served only from versions whose year is HIGH confidence (an
-- explicit heading, or at least two agreeing signals, one of them strong) and that carry no
-- hold. A hold records why a version's deadlines are withheld: a conflict, a single signal,
-- dates outside the plausible window of the assigned year, an unresolved review.
--
-- (8) Amending notices. A Proroga or Rettifica replaces dates of a call. Its rows supersede
-- the matching rows (same event_key and applies_to) of the amended call; an answer shows
-- both and cites both documents. If the call a notice amends is not identified, the notice
-- is flagged and every deadline served from a call on the pages that link the notice
-- carries a warning.
ALTER TABLE document_versions
    ADD COLUMN year_source     text[],
    ADD COLUMN year_confidence text CHECK (year_confidence IN ('high', 'medium', 'conflict')),
    ADD COLUMN deadline_hold   text,
    ADD CONSTRAINT document_versions_year_evidence_consistent CHECK (
        -- a year that is trusted at all has a year; a conflict has none
        (year_confidence IN ('high', 'medium') AND academic_year IS NOT NULL AND year_source IS NOT NULL)
        OR (year_confidence = 'conflict' AND academic_year IS NULL)
        OR year_confidence IS NULL
    );

COMMENT ON COLUMN document_versions.year_source IS 'the signals behind academic_year: heading, name_year, name_prefix, current_page, upload_folder';
COMMENT ON COLUMN document_versions.year_confidence IS 'high: explicit heading or >= 2 agreeing signals (one strong); medium: one signal (review); conflict: strong signals disagree (review, no year); NULL: not assessed';
COMMENT ON COLUMN document_versions.deadline_hold IS 'why this version''s deadlines are withheld; NULL = none. servable_deadlines serves nothing from a held version';

-- the pages that link to a document: a call on a page that links an unresolved notice is warned
ALTER TABLE documents ADD COLUMN linked_from text[] NOT NULL DEFAULT '{}';
COMMENT ON COLUMN documents.linked_from IS 'paths of the pages that link to this document, as seen by the crawler';
CREATE INDEX documents_linked_from_idx ON documents USING gin (linked_from);

ALTER TABLE deadlines
    ADD COLUMN supersedes_id bigint REFERENCES deadlines (id) ON DELETE SET NULL,
    ADD CONSTRAINT deadlines_not_self_superseding CHECK (supersedes_id IS NULL OR supersedes_id <> id);
COMMENT ON COLUMN deadlines.supersedes_id IS 'the row of an amended call that this row of an amending notice replaces (same event_key and applies_to)';
CREATE INDEX deadlines_supersedes_idx ON deadlines (supersedes_id) WHERE supersedes_id IS NOT NULL;

CREATE TABLE document_amendments (
    id                  bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    notice_document_id  bigint  NOT NULL REFERENCES documents (id) ON DELETE CASCADE,
    amended_document_id bigint  REFERENCES documents (id) ON DELETE SET NULL, -- NULL: no call identified
    confidence          text    NOT NULL CHECK (confidence IN ('high', 'medium', 'low', 'none')),
    reasons             text[]  NOT NULL DEFAULT '{}',    -- same_page, title_match=1.00, link_text_prefix=7w, reference=3443/2026, ambiguous: ...
    candidates          jsonb   NOT NULL DEFAULT '[]',    -- every call considered, with its score, for the reviewer
    ambiguous           boolean NOT NULL DEFAULT false,
    linking_pages       text[]  NOT NULL DEFAULT '{}',    -- pages that link the notice
    review_status       text    NOT NULL DEFAULT 'unreviewed' CHECK (review_status IN ('unreviewed', 'confirmed', 'rejected')),
    reviewed_by         text,
    reviewed_at         timestamptz,
    review_note         text,
    created_at          timestamptz NOT NULL DEFAULT now(),
    UNIQUE (notice_document_id),
    CHECK (amended_document_id IS NULL OR amended_document_id <> notice_document_id),
    -- a high-confidence link names its call
    CHECK (confidence <> 'high' OR amended_document_id IS NOT NULL)
);

-- A link is RESOLVED, and its notice's rows may supersede the call's rows, when the call is
-- identified with high confidence and nobody rejected the link, or a reviewer confirmed it.
CREATE VIEW resolved_amendments AS
SELECT *
FROM document_amendments
WHERE amended_document_id IS NOT NULL
  AND ((confidence = 'high' AND review_status <> 'rejected') OR review_status = 'confirmed');

-- Pages that link a notice whose call is not identified.
CREATE VIEW notice_warning_pages AS
SELECT DISTINCT page
FROM document_amendments a
CROSS JOIN LATERAL unnest(a.linking_pages) AS page
WHERE NOT EXISTS (SELECT 1 FROM resolved_amendments r WHERE r.id = a.id);

-- Documents (calls) whose deadlines are served with "a newer notice exists — check the source".
CREATE VIEW documents_with_newer_notice AS
SELECT DISTINCT d.id AS document_id
FROM documents d
JOIN notice_warning_pages w ON w.page = ANY (d.linked_from);

-- The ONE definition of which deadline rows may be shown (replaces migration 8's). Rows of
-- a superseded call stay: an answer shows the original date next to the new one.
-- superseded_by_id is the newest servable row that replaces this one.
CREATE OR REPLACE VIEW servable_deadlines AS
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

-- +goose Down
-- a view cannot lose columns with CREATE OR REPLACE: drop it and rebuild migration 8's definition
DROP VIEW servable_deadlines;
DROP VIEW documents_with_newer_notice;
DROP VIEW notice_warning_pages;
DROP VIEW resolved_amendments;
DROP TABLE document_amendments;

DROP INDEX deadlines_supersedes_idx;
ALTER TABLE deadlines DROP CONSTRAINT deadlines_not_self_superseding, DROP COLUMN supersedes_id;

DROP INDEX documents_linked_from_idx;
ALTER TABLE documents DROP COLUMN linked_from;

ALTER TABLE document_versions
    DROP CONSTRAINT document_versions_year_evidence_consistent,
    DROP COLUMN deadline_hold,
    DROP COLUMN year_confidence,
    DROP COLUMN year_source;

CREATE VIEW servable_deadlines AS
SELECT *
FROM deadlines
WHERE is_current
  AND quote_verified
  AND date_in_quote
  AND review_status <> 'rejected';
