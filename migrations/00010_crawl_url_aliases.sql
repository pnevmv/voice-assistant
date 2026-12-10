-- +goose Up
-- A document can be reachable under several URLs: an old address that redirects to a
-- new one, or the same page published at two addresses without a canonical tag (the
-- scholarship hub at /borse-studio-regionali and at a /servizi/supporto-studio/...
-- address). That is ONE document with several URLs, not two documents (ADR-0014).
-- crawl_urls already maps many URLs to one document (document_id); this records what
-- the alias model and the weekly sitemap read need.
--
-- documents.canonical_url is the URL cited to users. Rule: the URL present in the
-- sitemap; otherwise the final redirect target (ties: a redirect target, then the
-- shorter URL, then alphabetical). Every other URL of the document keeps its own
-- crawl_urls row with alias_reason set, so a fetch of either address is recognised.
ALTER TABLE crawl_urls
    ADD COLUMN in_sitemap      boolean     NOT NULL DEFAULT false,
    ADD COLUMN sitemap_lastmod timestamptz,
    ADD COLUMN alias_reason    text        CHECK (alias_reason IN ('redirect', 'same_content')),
    ADD CONSTRAINT crawl_urls_alias_has_document CHECK (alias_reason IS NULL OR document_id IS NOT NULL);

COMMENT ON COLUMN crawl_urls.in_sitemap IS 'listed in the last sitemap read; the citation rule prefers such a URL';
COMMENT ON COLUMN crawl_urls.sitemap_lastmod IS 'lastmod from the last sitemap read: the CMS node last-save time (ADR-0014)';
COMMENT ON COLUMN crawl_urls.alias_reason IS 'NULL for the canonical URL of its document; otherwise why this URL is the same document';

-- List the URLs of one document (its aliases).
CREATE INDEX crawl_urls_document_idx ON crawl_urls (document_id) WHERE document_id IS NOT NULL;

COMMENT ON COLUMN documents.canonical_url IS 'the URL cited to users; other URLs of the document are crawl_urls rows with the same document_id';

-- +goose Down
COMMENT ON COLUMN documents.canonical_url IS NULL;
DROP INDEX crawl_urls_document_idx;
ALTER TABLE crawl_urls
    DROP CONSTRAINT crawl_urls_alias_has_document,
    DROP COLUMN alias_reason,
    DROP COLUMN sitemap_lastmod,
    DROP COLUMN in_sitemap;
