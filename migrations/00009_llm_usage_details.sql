-- +goose Up
-- The gateway's usage record carries more than the first llm_usage draft: cached
-- and reasoning tokens (reasoning is billed as output), the provider's own ids,
-- region and rate limits, and the raw usage object. cost_usd is widened because a
-- single small-model call costs about $0.00005: numeric(12,6) would round every
-- row by up to ~1% and the error would not average out in sums of tiny calls.
ALTER TABLE llm_usage
    ALTER COLUMN cost_usd TYPE numeric(14, 8),
    ADD COLUMN stream               boolean NOT NULL DEFAULT false,
    ADD COLUMN finish_reason        text,
    ADD COLUMN total_tokens         integer NOT NULL DEFAULT 0,
    ADD COLUMN cached_prompt_tokens integer NOT NULL DEFAULT 0,
    ADD COLUMN reasoning_tokens     integer NOT NULL DEFAULT 0,
    ADD COLUMN http_status          integer,
    ADD COLUMN provider_request_id  text,
    ADD COLUMN provider_response_id text,
    ADD COLUMN provider_model       text,   -- model/version the provider reports; "model" is what we asked for
    ADD COLUMN region               text,
    ADD COLUMN rate_limit           jsonb,
    ADD COLUMN raw_usage            jsonb;

-- Look up one request (support, "why was this call expensive?"). Not unique:
-- callers may reuse an X-Request-Id.
CREATE INDEX llm_usage_request_idx ON llm_usage (request_id);

-- +goose Down
DROP INDEX llm_usage_request_idx;
ALTER TABLE llm_usage
    DROP COLUMN raw_usage,
    DROP COLUMN rate_limit,
    DROP COLUMN region,
    DROP COLUMN provider_model,
    DROP COLUMN provider_response_id,
    DROP COLUMN provider_request_id,
    DROP COLUMN http_status,
    DROP COLUMN reasoning_tokens,
    DROP COLUMN cached_prompt_tokens,
    DROP COLUMN total_tokens,
    DROP COLUMN finish_reason,
    DROP COLUMN stream,
    ALTER COLUMN cost_usd TYPE numeric(12, 6);
