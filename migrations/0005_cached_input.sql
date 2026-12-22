-- A lower price for input tokens the provider read from its own prompt cache.
--
-- Not to be confused with usage_events.cached and usage_hourly.cached_requests: those count answers served from the
-- gateway's response cache, which cost nothing.

-- NULL means "same as input", so existing prices keep charging what they did.
ALTER TABLE prices ADD COLUMN cached_input_per_mtok_micros BIGINT NULL AFTER input_per_mtok_micros;

-- Part of prompt_tokens / tokens_in, not in addition to them.
ALTER TABLE usage_events ADD COLUMN cached_prompt_tokens INT NOT NULL DEFAULT 0;
ALTER TABLE usage_hourly ADD COLUMN tokens_in_cached BIGINT NOT NULL DEFAULT 0;
