-- Add OpenRouter compatibility mode and structured output max retries to api_keys table
ALTER TABLE api_keys
    ADD COLUMN IF NOT EXISTS openrouter_compat BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS openrouter_schema_max_retries INTEGER NOT NULL DEFAULT 2;

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conname = 'api_keys_openrouter_schema_max_retries_range'
          AND conrelid = 'api_keys'::regclass
    ) THEN
        ALTER TABLE api_keys
            ADD CONSTRAINT api_keys_openrouter_schema_max_retries_range
            CHECK (openrouter_schema_max_retries >= 0 AND openrouter_schema_max_retries <= 5);
    END IF;
END $$;

COMMENT ON COLUMN api_keys.openrouter_compat IS
    'Whether OpenRouter compatibility mode (request sanitization, /api/v1 routes, structured output engine) is enabled for this API key';

COMMENT ON COLUMN api_keys.openrouter_schema_max_retries IS
    'Maximum repair retry rounds for json_schema/json_object structured output when openrouter_compat is enabled (0-5, default 2)';
