-- +goose Up
-- Some calls are for a CALENDAR year, not an academic year: the 2026 rent-contribution
-- bando is "per l'anno 2026" (rent from January to September 2026) for students
-- enrolled in a.a. 2025/26. Its title says 2026; the a.a. printed in its text is the
-- eligibility year (ADR-0014, decision 6).
--
-- Mapping rule: a call for calendar year Y is stored with academic_year = (Y-1)/Y, the
-- academic year RUNNING WHEN Y BEGINS (2026 -> 2025/26, 2027 -> 2026/27), and with
-- year_kind = 'calendar' and calendar_year = Y. Retrieval filters keep using
-- academic_year unchanged; an answer can still say "a call for the calendar year 2026".
ALTER TABLE document_versions
    ADD COLUMN year_kind     text NOT NULL DEFAULT 'academic' CHECK (year_kind IN ('academic', 'calendar')),
    ADD COLUMN calendar_year integer CHECK (calendar_year BETWEEN 2000 AND 2100),
    ADD CONSTRAINT document_versions_year_kind_consistent CHECK (
        (year_kind = 'academic' AND calendar_year IS NULL)
        OR (year_kind = 'calendar'
            AND calendar_year IS NOT NULL
            AND academic_year IS NOT NULL
            AND academic_year = (calendar_year - 1)::text || '/' || lpad(((calendar_year) % 100)::text, 2, '0'))
    );

COMMENT ON COLUMN document_versions.year_kind IS 'academic: academic_year is the year the document states; calendar: the document is for the calendar year calendar_year and academic_year is MAPPED to (Y-1)/Y';
COMMENT ON COLUMN document_versions.calendar_year IS 'the calendar year a calendar-year call is for (2026); NULL for an academic-year document';

-- +goose Down
ALTER TABLE document_versions
    DROP CONSTRAINT document_versions_year_kind_consistent,
    DROP COLUMN calendar_year,
    DROP COLUMN year_kind;
