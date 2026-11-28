package engine

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// makeDB writes a small database with two linked tables and some rows.
func makeDB(t *testing.T, path string, extra ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(DELETE)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	stmts := append([]string{
		`PRAGMA page_size = 4096`,
		`CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT NOT NULL)`,
		`CREATE TABLE tags (id INTEGER PRIMARY KEY, note_id INTEGER REFERENCES notes(id), name TEXT)`,
		`CREATE INDEX notes_body ON notes(body)`,
	}, extra...)
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	tx, _ := db.Begin()
	for i := 0; i < 3000; i++ {
		if _, err := tx.Exec(`INSERT INTO notes (body) VALUES (?)`, fmt.Sprintf("note %d %s", i, strings.Repeat("x", i%200))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO tags (note_id, name) SELECT id, 'tag' FROM notes WHERE id % 10 = 0`); err != nil {
		t.Fatal(err)
	}
}

func TestCheckSQLiteGood(t *testing.T) {
	p := filepath.Join(t.TempDir(), "good.db")
	makeDB(t, p)
	rep := CheckSQLite(context.Background(), p)
	st, why := rep.Verdict()
	if st != "passed" || rep.Tables != 2 {
		t.Fatalf("good database: %s (%s), %+v", st, why, rep)
	}
}

func TestCheckSQLiteCorrupted(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bad.db")
	makeDB(t, p)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) < 4096*8 {
		t.Fatalf("test database too small: %d bytes", len(b))
	}
	// scribble over a few pages in the middle (page 1, the schema, stays)
	for i := 4096 * 3; i < 4096*6; i++ {
		b[i] = byte(i * 7)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	rep := CheckSQLite(context.Background(), p)
	st, why := rep.Verdict()
	if st != "failed" {
		t.Fatalf("a corrupted database must fail, got %s (%s) %+v", st, why, rep)
	}
	if rep.Error != "" || rep.Tables != 2 {
		t.Fatalf("it should open and fail the integrity check itself, got %+v", rep)
	}
	t.Logf("corrupted: %s", why)
}

func TestCheckSQLiteNotADatabase(t *testing.T) {
	dir := t.TempDir()
	junk := filepath.Join(dir, "junk.db")
	_ = os.WriteFile(junk, []byte("this is not a database at all, just some text"), 0o600)
	empty := filepath.Join(dir, "empty.db")
	_ = os.WriteFile(empty, nil, 0o600)
	for _, p := range []string{junk, empty, filepath.Join(dir, "missing.db")} {
		rep := CheckSQLite(context.Background(), p)
		if st, _ := rep.Verdict(); st != "failed" || rep.Error == "" {
			t.Errorf("%s: want failed with an error, got %s %+v", filepath.Base(p), st, rep)
		}
	}
}

func TestCheckSQLiteNoTables(t *testing.T) {
	p := filepath.Join(t.TempDir(), "none.db")
	db, err := sql.Open("sqlite", "file:"+p)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`CREATE TABLE x (a); DROP TABLE x;`)
	db.Close()
	if st, why := CheckSQLite(context.Background(), p).Verdict(); st != "failed" || !strings.Contains(why, "no tables") {
		t.Fatalf("a database without tables must fail, got %s (%s)", st, why)
	}
}

func TestCheckSQLiteBrokenLinks(t *testing.T) {
	p := filepath.Join(t.TempDir(), "links.db")
	makeDB(t, p, `PRAGMA foreign_keys = OFF`)
	db, _ := sql.Open("sqlite", "file:"+p)
	if _, err := db.Exec(`INSERT INTO tags (note_id, name) VALUES (999999, 'orphan')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	rep := CheckSQLite(context.Background(), p)
	if st, _ := rep.Verdict(); st != "warning" || rep.ForeignKeyProblems != 1 || rep.ForeignKeyTables[0] != "tags" {
		t.Fatalf("a row pointing nowhere should warn, got %s %+v", st, rep)
	}
}

func TestSafeExtraMount(t *testing.T) {
	for src, want := range map[string]bool{"/": false, "/var/run/docker.sock": false, "/home/u/media": true, "/usr/share/zoneinfo": true} {
		if got := safeExtraMount(src, src); got != want {
			t.Errorf("%s: %v, want %v", src, got, want)
		}
	}
}
