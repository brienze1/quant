package db

import (
	"database/sql"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

func TestMigrateWorkspaceAgentCliCommandCarriesTheValueOver(t *testing.T) {
	conn, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// A crew-era workspaces table, after alterStatements added the new column.
	for _, stmt := range []string{
		`CREATE TABLE workspaces (id TEXT PRIMARY KEY, name TEXT NOT NULL, crew_cli_command TEXT NOT NULL DEFAULT '')`,
		`ALTER TABLE workspaces ADD COLUMN agent_cli_command TEXT NOT NULL DEFAULT ''`,
		`INSERT INTO workspaces (id, name, crew_cli_command) VALUES ('w1', 'DA', 'claude-da'), ('w2', 'Default', '')`,
	} {
		if _, err := conn.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	if err := migrateWorkspaceAgentCliCommand(conn); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	var got string
	if err := conn.QueryRow(`SELECT agent_cli_command FROM workspaces WHERE id = 'w1'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "claude-da" {
		t.Errorf("agent_cli_command = %q, want the old crew_cli_command value", got)
	}
	var n int
	_ = conn.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('workspaces') WHERE name = 'crew_cli_command'`).Scan(&n)
	if n != 0 {
		t.Error("the old crew_cli_command column should be dropped")
	}

	// Running again is a no-op.
	if err := migrateWorkspaceAgentCliCommand(conn); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
}
