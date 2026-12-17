//go:build wasm

package tests_test

import (
	"testing"
	"time"

	. "webtyp.com/model"
	"webtyp.com/storage"
)

func TestBeginTx_ReadOutsideTheTxLeavesItWorking(t *testing.T) {
	db := SetupDB(t, "tx_join_db", &User{}, &Product{})

	txExec, ok := db.(storage.TxExecutor)
	if !ok {
		t.Fatal("db does not implement storage.TxExecutor")
	}
	tx, err := txExec.BeginTx()
	if err != nil {
		t.Fatalf("BeginTx failed: %v", err)
	}
	defer tx.Rollback()

	insertUser := func(u User) {
		q := storage.Query{
			Action:  storage.ActionCreate,
			Table:   "user",
			Columns: []string{"ID", "Name", "Email"},
			Values:  []any{u.ID, u.Name, u.Email},
		}
		if _, err := tx.Exec("", q, &u); err != nil {
			t.Fatalf("insert %s failed: %v", u.ID, err)
		}
	}

	insertUser(User{ID: "u1", Name: "Ana", Email: "ana@example.com"})

	// Read from another table through the connection (not tx), as cross-module readers do.
	rows, err := db.Query("", storage.Query{Action: storage.ActionReadAll, Table: "product"}, &Product{}, func() Model { return &Product{} })
	if err != nil {
		t.Fatalf("outside read failed: %v", err)
	}
	rows.Close()

	insertUser(User{ID: "u2", Name: "Luis", Email: "luis@example.com"})

	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	got, err := db.Query("", storage.Query{Action: storage.ActionReadAll, Table: "user"}, &User{}, func() Model { return &User{} })
	if err != nil {
		t.Fatalf("ReadAll users failed: %v", err)
	}
	defer got.Close()

	count := 0
	for got.Next() {
		count++
	}
	if count != 2 {
		t.Fatalf("want 2 users, got %d", count)
	}
}

func TestBeginTx_StaysOpenWhileGoWaits(t *testing.T) {
	db := SetupDB(t, "tx_keepalive_db", &User{})

	txExec, ok := db.(storage.TxExecutor)
	if !ok {
		t.Fatal("db does not implement storage.TxExecutor")
	}
	tx, err := txExec.BeginTx()
	if err != nil {
		t.Fatalf("BeginTx failed: %v", err)
	}
	defer tx.Rollback()

	insertUser := func(u User) {
		q := storage.Query{
			Action:  storage.ActionCreate,
			Table:   "user",
			Columns: []string{"ID", "Name", "Email"},
			Values:  []any{u.ID, u.Name, u.Email},
		}
		if _, err := tx.Exec("", q, &u); err != nil {
			t.Fatalf("insert %s failed: %v", u.ID, err)
		}
	}

	insertUser(User{ID: "u1", Name: "Ana", Email: "ana@example.com"})
	time.Sleep(50 * time.Millisecond)
	insertUser(User{ID: "u2", Name: "Luis", Email: "luis@example.com"})

	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	got, err := db.Query("", storage.Query{Action: storage.ActionReadAll, Table: "user"}, &User{}, func() Model { return &User{} })
	if err != nil {
		t.Fatalf("ReadAll users failed: %v", err)
	}
	defer got.Close()

	count := 0
	for got.Next() {
		count++
	}
	if count != 2 {
		t.Fatalf("want 2 users, got %d", count)
	}
}

func TestBeginTx_EndsWhenIndexedDBAbortsIt(t *testing.T) {
	db := SetupDB(t, "tx_abort_db", &User{})

	txExec, ok := db.(storage.TxExecutor)
	if !ok {
		t.Fatal("db does not implement storage.TxExecutor")
	}
	tx, err := txExec.BeginTx()
	if err != nil {
		t.Fatalf("BeginTx failed: %v", err)
	}

	dup := User{ID: "dup-1", Name: "Ana", Email: "ana@example.com"}
	q := storage.Query{
		Action:  storage.ActionCreate,
		Table:   "user",
		Columns: []string{"ID", "Name", "Email"},
		Values:  []any{dup.ID, dup.Name, dup.Email},
	}
	if _, err := tx.Exec("", q, &dup); err != nil {
		t.Fatalf("first insert failed: %v", err)
	}
	// Second insert with same PK causes IndexedDB to abort the transaction.
	_, _ = tx.Exec("", q, &dup)

	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback after abort failed: %v", err)
	}

	after := User{ID: "ok-1", Name: "Luis", Email: "luis@example.com"}
	afterQ := storage.Query{
		Action:  storage.ActionCreate,
		Table:   "user",
		Columns: []string{"ID", "Name", "Email"},
		Values:  []any{after.ID, after.Name, after.Email},
	}
	if _, err := db.Exec("", afterQ, &after); err != nil {
		t.Fatalf("normal write after aborted tx failed: %v", err)
	}
}

func TestBeginTx_SeesItsOwnWritesOthersOnlyAfterCommit(t *testing.T) {
	db := SetupDB(t, "tx_own_writes_db", &User{})
	txExec := db.(storage.TxExecutor)
	tx, err := txExec.BeginTx()
	if err != nil {
		t.Fatalf("BeginTx failed: %v", err)
	}
	defer tx.Rollback()

	u := User{ID: "u1", Name: "Ana", Email: "ana@example.com"}
	create := storage.Query{Action: storage.ActionCreate, Table: "user", Columns: []string{"ID", "Name", "Email"}, Values: []any{u.ID, u.Name, u.Email}}
	if _, err := tx.Exec("", create, &u); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	time.Sleep(20 * time.Millisecond) // Go waits on something else (WebCrypto, a timer) in the middle of the transaction

	byID := storage.Query{Action: storage.ActionReadOne, Table: "user", Conditions: []storage.Condition{storage.Eq("ID", "u1")}}
	var inside User
	if err := tx.QueryRow("", byID, &inside).Scan(); err != nil {
		t.Fatalf("the transaction must read its own write: %v", err)
	}
	var outside User
	if err := db.QueryRow("", byID, &outside).Scan(); err == nil {
		t.Fatal("a read outside the transaction must not see its write before Commit")
	}
	if _, err := tx.Exec("", create, &u); !storage.IsDuplicate(err) {
		t.Fatalf("a key written in the transaction must be a duplicate, got %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}
	if err := db.QueryRow("", byID, &outside).Scan(); err != nil {
		t.Fatalf("after Commit the write is stored: %v", err)
	}
}

func TestBeginTx_RollbackStoresNothing(t *testing.T) {
	db := SetupDB(t, "tx_rollback_db", &User{})
	tx, err := db.(storage.TxExecutor).BeginTx()
	if err != nil {
		t.Fatalf("BeginTx failed: %v", err)
	}
	u := User{ID: "u1", Name: "Ana", Email: "ana@example.com"}
	if _, err := tx.Exec("", storage.Query{Action: storage.ActionCreate, Table: "user", Columns: []string{"ID", "Name", "Email"}, Values: []any{u.ID, u.Name, u.Email}}, &u); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback failed: %v", err)
	}
	var got User
	if err := db.QueryRow("", storage.Query{Action: storage.ActionReadOne, Table: "user", Conditions: []storage.Condition{storage.Eq("ID", "u1")}}, &got).Scan(); err == nil {
		t.Fatal("a rolled back write must not be stored")
	}
}
