package sqlite

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestExecQueryTx(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	durability, err := db.QueryRow("PRAGMA synchronous")
	if err != nil || durability.Int("synchronous") != 2 {
		t.Fatalf("expected FULL synchronous setting, got %v, %v", durability, err)
	}
	if err := db.Script("CREATE TABLE x(a INTEGER, b TEXT, c BLOB, d REAL)"); err != nil {
		t.Fatal(err)
	}
	if _, n, err := db.Exec("INSERT INTO x VALUES(?,?,?,?)", 1, "héllo", []byte{0, 1}, 1.5); err != nil || n != 1 {
		t.Fatal(err, n)
	}
	r, err := db.QueryRow("SELECT * FROM x")
	if err != nil || r.Int("a") != 1 || r.Str("b") != "héllo" || len(r["c"].([]byte)) != 2 || r["d"].(float64) != 1.5 {
		t.Fatalf("row %v %v", r, err)
	}
	boom := errors.New("boom")
	if err := db.Tx(func(tx *Tx) error {
		_, _, _ = tx.Exec("INSERT INTO x(a) VALUES(2)")
		return boom
	}); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	rows, _ := db.Query("SELECT a FROM x")
	if len(rows) != 1 {
		t.Fatalf("rollback failed: %d rows", len(rows))
	}
	if _, err := db.QueryRow("SELECT a FROM x WHERE a=99"); !errors.Is(err, ErrNoRows) {
		t.Fatal(err)
	}
	if _, _, err := db.Exec("INSERT INTO x(a) VALUES(?)"); err == nil {
		t.Fatal("arg count mismatch not detected")
	}
}

func TestFailedCommitRollsBackBeforeConnectionReuse(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Script(`CREATE TABLE parent(id INTEGER PRIMARY KEY);
CREATE TABLE child(parent_id INTEGER REFERENCES parent(id) DEFERRABLE INITIALLY DEFERRED)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Tx(func(tx *Tx) error {
		_, _, err := tx.Exec("INSERT INTO child VALUES(1)")
		return err
	}); err == nil {
		t.Fatal("commit accepted a deferred foreign key violation")
	}
	if err := db.Tx(func(tx *Tx) error {
		row, err := tx.QueryRow("SELECT COUNT(*) AS count FROM child")
		if err != nil {
			return err
		}
		if row.Int("count") != 0 {
			t.Fatal("uncommitted row survived")
		}
		_, _, err = tx.Exec("INSERT INTO parent VALUES(1)")
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
