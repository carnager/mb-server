package replicate

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestDue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mb.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE mb_server_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
		INSERT INTO mb_server_meta VALUES ('timestamp', '2026-12-30 13:01:16.237026+00')`); err != nil {
		t.Fatal(err)
	}
	u, err := Open(t.Context(), path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	for now, want := range map[string]bool{
		"2026-12-30T14:00:00Z":      false,
		"2027-01-06T13:01:00Z":      false,
		"2027-01-06T13:02:00Z":      true,
		"2027-01-06T14:01:00+01:00": false,
		"2027-03-01T00:00:00Z":      true,
	} {
		at, _ := time.Parse(time.RFC3339, now)
		if got, err := u.due(t.Context(), at); err != nil || got != want {
			t.Errorf("%s: %v, %v", now, got, err)
		}
	}
}
