package provenance

import (
	"database/sql"
	"testing"
)

// SnapshotAuditedDurableTablesForTest exposes the same value-preserving,
// schema-classifying retry oracle to the external public-API tests.
func SnapshotAuditedDurableTablesForTest(t *testing.T, db *sql.DB) map[string][][]string {
	t.Helper()
	return snapshotSQLTables(t, db, auditedSnapshotTableNames(t, db)...)
}
