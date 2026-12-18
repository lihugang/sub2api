-- OpenRouter compatibility mode request aggregation, logical round billing, and key-level debug logging

-- 1. Admin-only per-API-key debug logging configuration on api_keys
ALTER TABLE api_keys
    ADD COLUMN IF NOT EXISTS openrouter_debug_logging BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS openrouter_debug_retention_days INTEGER NOT NULL DEFAULT 7;

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conname = 'api_keys_openrouter_debug_retention_days_range'
          AND conrelid = 'api_keys'::regclass
    ) THEN
        ALTER TABLE api_keys
            ADD CONSTRAINT api_keys_openrouter_debug_retention_days_range
            CHECK (openrouter_debug_retention_days >= 1 AND openrouter_debug_retention_days <= 90);
    END IF;
END $$;

COMMENT ON COLUMN api_keys.openrouter_debug_logging IS
    'Admin-only toggle: whether full 4-stage debug payloads are captured for OpenRouter compatibility mode requests';

COMMENT ON COLUMN api_keys.openrouter_debug_retention_days IS
    'Admin-only retention period in days (1-90, default 7) for OpenRouter debug payload bodies before scheduled cleanup';

-- 2. Nullable correlation key on usage_logs (historical rows remain NULL)
ALTER TABLE usage_logs
    ADD COLUMN IF NOT EXISTS openrouter_request_id VARCHAR(128) NULL;

CREATE INDEX IF NOT EXISTS idx_usage_logs_openrouter_request_id
    ON usage_logs (openrouter_request_id)
    WHERE openrouter_request_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_usage_logs_created_at_openrouter_request_id
    ON usage_logs (created_at, openrouter_request_id)
    WHERE openrouter_request_id IS NOT NULL;

COMMENT ON COLUMN usage_logs.openrouter_request_id IS
    'Links per-round usage_logs rows to openrouter_requests.request_uid; NULL for non-OpenRouter and historical rows';

-- 3. Aggregated OpenRouter request master records
CREATE TABLE IF NOT EXISTS openrouter_requests (
    id BIGSERIAL PRIMARY KEY,
    request_uid VARCHAR(128) NOT NULL,
    user_id BIGINT NOT NULL,
    api_key_id BIGINT NOT NULL,
    group_id BIGINT NULL,
    requested_model VARCHAR(200) NOT NULL DEFAULT '',
    stream BOOLEAN NOT NULL DEFAULT FALSE,
    structured_output BOOLEAN NOT NULL DEFAULT FALSE,
    response_format_type VARCHAR(32) NOT NULL DEFAULT '',
    round_count INTEGER NOT NULL DEFAULT 1,
    http_status INTEGER NOT NULL DEFAULT 200,
    terminal_type VARCHAR(64) NOT NULL DEFAULT 'completed',
    error_summary TEXT NULL,
    total_input_tokens INTEGER NOT NULL DEFAULT 0,
    total_output_tokens INTEGER NOT NULL DEFAULT 0,
    total_cache_creation_tokens INTEGER NOT NULL DEFAULT 0,
    total_cache_read_tokens INTEGER NOT NULL DEFAULT 0,
    total_tokens INTEGER NOT NULL DEFAULT 0,
    total_standard_cost DECIMAL(20, 10) NOT NULL DEFAULT 0,
    total_actual_cost DECIMAL(20, 10) NOT NULL DEFAULT 0,
    total_account_cost DECIMAL(20, 10) NOT NULL DEFAULT 0,
    total_duration_ms INTEGER NOT NULL DEFAULT 0,
    first_token_ms INTEGER NULL,
    debug_logged BOOLEAN NOT NULL DEFAULT FALSE,
    debug_expired BOOLEAN NOT NULL DEFAULT FALSE,
    debug_expires_at TIMESTAMPTZ NULL,
    debug_cleaned_at TIMESTAMPTZ NULL,
    client_request_body TEXT NULL,
    client_request_truncated BOOLEAN NOT NULL DEFAULT FALSE,
    client_response_body TEXT NULL,
    client_response_truncated BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_openrouter_requests_request_uid UNIQUE (request_uid)
);

CREATE INDEX IF NOT EXISTS idx_openrouter_requests_created_at
    ON openrouter_requests (created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_openrouter_requests_user_created_at
    ON openrouter_requests (user_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_openrouter_requests_api_key_created_at
    ON openrouter_requests (api_key_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_openrouter_requests_group_created_at
    ON openrouter_requests (group_id, created_at DESC, id DESC)
    WHERE group_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_openrouter_requests_debug_cleanup
    ON openrouter_requests (debug_expires_at)
    WHERE debug_logged = TRUE AND debug_expired = FALSE AND debug_expires_at IS NOT NULL;

-- 4. Logical round details (excludes internal failover attempts within a round)
CREATE TABLE IF NOT EXISTS openrouter_request_rounds (
    id BIGSERIAL PRIMARY KEY,
    openrouter_request_id BIGINT NOT NULL REFERENCES openrouter_requests(id) ON DELETE CASCADE,
    round_index INTEGER NOT NULL,
    round_kind VARCHAR(32) NOT NULL DEFAULT 'initial',
    usage_log_request_id VARCHAR(128) NULL,
    account_id BIGINT NULL,
    account_name VARCHAR(200) NULL,
    platform VARCHAR(64) NULL,
    channel_id BIGINT NULL,
    upstream_model VARCHAR(200) NULL,
    upstream_endpoint VARCHAR(512) NULL,
    http_status INTEGER NOT NULL DEFAULT 0,
    status VARCHAR(32) NOT NULL DEFAULT 'completed',
    validation_summary TEXT NULL,
    input_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    cache_creation_tokens INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens INTEGER NOT NULL DEFAULT 0,
    total_tokens INTEGER NOT NULL DEFAULT 0,
    standard_cost DECIMAL(20, 10) NOT NULL DEFAULT 0,
    actual_cost DECIMAL(20, 10) NOT NULL DEFAULT 0,
    account_rate_multiplier DECIMAL(10, 4) NULL,
    account_cost DECIMAL(20, 10) NOT NULL DEFAULT 0,
    duration_ms INTEGER NOT NULL DEFAULT 0,
    first_token_ms INTEGER NULL,
    upstream_request_body TEXT NULL,
    upstream_request_truncated BOOLEAN NOT NULL DEFAULT FALSE,
    upstream_response_body TEXT NULL,
    upstream_response_truncated BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_openrouter_request_rounds_req_idx UNIQUE (openrouter_request_id, round_index)
);
