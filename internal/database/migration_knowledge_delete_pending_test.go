package database

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSQLiteMigrationAddsKnowledgeDeleteCleanupPending(t *testing.T) {
	root := sqliteRepoRoot(t)
	dbPath := filepath.Join(t.TempDir(), "knowledge-delete-pending.db")
	chdirAndRestore(t, copySQLiteMigrationsThrough(t, root, 53))
	opts := MigrationOptions{SQLiteDBPath: dbPath}
	require.NoError(t, RunMigrationsWithOptions("sqlite3://unused", opts))
	db := openSQLiteDB(t, dbPath)
	_, err := db.Exec(`INSERT INTO knowledges (id, tenant_id, knowledge_base_id, type, title, source)
		VALUES ('legacy', 1, 'kb', 'file', 'legacy.txt', 'manual')`)
	require.NoError(t, err)

	chdirAndRestore(t, root)
	require.NoError(t, RunMigrationsWithOptions("sqlite3://unused", opts))
	var pending bool
	require.NoError(t, db.QueryRow("SELECT delete_cleanup_pending FROM knowledges WHERE id = 'legacy'").Scan(&pending))
	require.False(t, pending, "existing rows must not become pending during migration")
	_, err = db.Exec("UPDATE knowledges SET delete_cleanup_pending = 1 WHERE id = 'legacy'")
	require.NoError(t, err)
	require.NoError(t, db.QueryRow("SELECT delete_cleanup_pending FROM knowledges WHERE id = 'legacy'").Scan(&pending))
	require.True(t, pending)
}
