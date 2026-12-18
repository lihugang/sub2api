package migrations

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenRouterRequestLogsMigration(t *testing.T) {
	entries, err := fs.ReadDir(FS, ".")
	require.NoError(t, err)

	var matches []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "254_") && strings.HasSuffix(entry.Name(), ".sql") {
			matches = append(matches, entry.Name())
		}
	}
	require.Equal(t, []string{"254_openrouter_request_logs.sql"}, matches)

	content, err := FS.ReadFile("254_openrouter_request_logs.sql")
	require.NoError(t, err)

	sql := strings.Join(strings.Fields(string(content)), " ")
	require.Contains(t, sql, "ADD COLUMN IF NOT EXISTS openrouter_debug_logging BOOLEAN NOT NULL DEFAULT FALSE")
	require.Contains(t, sql, "ADD COLUMN IF NOT EXISTS openrouter_debug_retention_days INTEGER NOT NULL DEFAULT 7")
	require.Contains(t, sql, "api_keys_openrouter_debug_retention_days_range")
	require.Contains(t, sql, "CHECK (openrouter_debug_retention_days >= 1 AND openrouter_debug_retention_days <= 90)")
	require.Contains(t, sql, "ADD COLUMN IF NOT EXISTS openrouter_request_id VARCHAR(128) NULL")
	require.Contains(t, sql, "idx_usage_logs_openrouter_request_id")
	require.Contains(t, sql, "idx_usage_logs_created_at_openrouter_request_id")
	require.Contains(t, sql, "CREATE TABLE IF NOT EXISTS openrouter_requests")
	require.Contains(t, sql, "CONSTRAINT uq_openrouter_requests_request_uid UNIQUE (request_uid)")
	require.Contains(t, sql, "idx_openrouter_requests_debug_cleanup")
	require.Contains(t, sql, "CREATE TABLE IF NOT EXISTS openrouter_request_rounds")
	require.Contains(t, sql, "REFERENCES openrouter_requests(id) ON DELETE CASCADE")
	require.Contains(t, sql, "CONSTRAINT uq_openrouter_request_rounds_req_idx UNIQUE (openrouter_request_id, round_index)")
}
