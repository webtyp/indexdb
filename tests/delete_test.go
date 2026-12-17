//go:build wasm

package tests_test

import (
	"testing"

	indexdb "webtyp.com/indexdb/frontend"
	"webtyp.com/storage"
)

// Delete removes all rows of an existing database and succeeds when the database does not exist.
func TestDelete_RemovesRows(t *testing.T) {
	name := "delete_removes_rows_test"
	db, err := indexdb.New(name, &User{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("", storage.Query{
		Action:  storage.ActionCreate,
		Table:   "user",
		Columns: []string{"ID", "Name", "Email"},
		Values:  []any{"1", "Ada", "ada@example.com"},
	}, &User{ID: "1", Name: "Ada", Email: "ada@example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := db.(interface{ Close() error }).Close(); err != nil {
		t.Fatal(err)
	}

	if err := indexdb.Delete(name); err != nil {
		t.Fatalf("Delete(%q) = %v", name, err)
	}

	db2, err := indexdb.New(name, &User{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db2.(interface{ Close() error }).Close() }()

	rows, err := db2.Query("", storage.Query{Action: storage.ActionReadAll, Table: "user"}, &User{})
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Fatal("expected 0 rows after Delete, got at least 1")
	}

	if err := indexdb.Delete("non_existent_db_for_delete_test"); err != nil {
		t.Fatalf("Delete(non-existent) = %v, want nil", err)
	}
}
