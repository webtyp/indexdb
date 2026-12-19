//go:build wasm

package tests_test

import (
	"testing"

	. "webtyp.com/model"
	"webtyp.com/storage"
)

// Bug seen 2026-12-19 in mjosefa-cms: the page died on start with «syscall/js: call of Value.Int on null» while the
// device wrote the `service` snapshot. The panic is copyStored (frontend/execute.go:718): it skips a column only when
// the stored value is undefined, and calls Int/Float/Bool/String/Get("length") on a null one.
// A row with a null column must be updatable: the columns the update does not name keep their value, null included.

// NullableCounter is a table with an integer column that may be stored null.
type NullableCounter struct {
	ID    string
	Name  string
	Count int64
	Note  []byte
}

func (m *NullableCounter) ModelName() string { return "nullable_counter" }
func (m *NullableCounter) Schema() []Field {
	return []Field{
		{Name: "ID", Type: Text(), DB: &FieldDB{PK: true}},
		{Name: "Name", Type: Text()},
		{Name: "Count", Type: Int()},
		{Name: "Note", Type: Blob()},
	}
}
func (m *NullableCounter) Pointers() []any {
	return []any{&m.ID, &m.Name, &m.Count, &m.Note}
}
func (m *NullableCounter) EncodeFields(wr FieldWriter) {}
func (m *NullableCounter) DecodeFields(r FieldReader)  {}
func (m *NullableCounter) IsNil() bool                 { return m == nil }

func TestUpdateKeepsNullIntegerColumn(t *testing.T) {
	db := SetupDB(t, "null_column_test", &NullableCounter{})

	row := NullableCounter{ID: "1", Name: "first"}
	_, err := db.Exec("", storage.Query{
		Action:  storage.ActionCreate,
		Table:   "nullable_counter",
		Columns: []string{"ID", "Name", "Count", "Note"},
		Values:  []any{row.ID, row.Name, nil, nil}, // the integer and the blob arrive null
	}, &row)
	if err != nil {
		t.Fatalf("creating a row with null columns: %v", err)
	}

	row.Name = "renamed"
	_, err = db.Exec("", storage.Query{
		Action:     storage.ActionUpdate,
		Table:      "nullable_counter",
		Columns:    []string{"Name"},
		Values:     []any{row.Name},
		Conditions: []storage.Condition{storage.Eq("ID", row.ID)},
	}, &row)
	if err != nil {
		t.Fatalf("updating a row whose integer column is null: %v", err)
	}

	var got NullableCounter
	if err := db.QueryRow("", storage.Query{
		Action:     storage.ActionReadOne,
		Table:      "nullable_counter",
		Conditions: []storage.Condition{storage.Eq("ID", "1")},
	}, &got).Scan(); err != nil {
		t.Fatalf("reading it back: %v", err)
	}
	if got.Name != "renamed" || got.Count != 0 {
		t.Fatalf("got %+v, want Name renamed and Count 0", got)
	}
}
