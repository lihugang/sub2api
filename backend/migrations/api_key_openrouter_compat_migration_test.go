package migrations

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAPIKeyOpenRouterCompatMigration(t *testing.T) {
	entries, err := fs.ReadDir(FS, ".")
	require.NoError(t, err)

	var matches []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "253_") && strings.HasSuffix(entry.Name(), ".sql") {
			matches = append(matches, entry.Name())
		}
	}
	require.Equal(t, []string{"253_api_key_openrouter_compat.sql"}, matches)

	content, err := FS.ReadFile("253_api_key_openrouter_compat.sql")
	require.NoError(t, err)

	sql := strings.Join(strings.Fields(string(content)), " ")
	require.Contains(t, sql, "ADD COLUMN IF NOT EXISTS openrouter_compat BOOLEAN NOT NULL DEFAULT FALSE")
	require.Contains(t, sql, "ADD COLUMN IF NOT EXISTS openrouter_schema_max_retries INTEGER NOT NULL DEFAULT 2")
	require.Contains(t, sql, "api_keys_openrouter_schema_max_retries_range")
	require.Contains(t, sql, "CHECK (openrouter_schema_max_retries >= 0 AND openrouter_schema_max_retries <= 5)")
	require.Contains(t, sql, "COMMENT ON COLUMN api_keys.openrouter_compat")
	require.Contains(t, sql, "COMMENT ON COLUMN api_keys.openrouter_schema_max_retries")
}
