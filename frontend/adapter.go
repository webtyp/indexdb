// Package frontend is IndexedDB as a storage.Conn: the browser keeps a module's data on the device, the same
// declarations the server keeps in SQL. Browser only (syscall/js); import it as indexdb "webtyp.com/indexdb/frontend".
package frontend

import (
	"sync"
	"syscall/js"

	"webtyp.com/await"
	"webtyp.com/fmt"
	"webtyp.com/model"
	"webtyp.com/storage"
)

type dbError string

func (e dbError) Error() string {
	return string(e)
}

const (
	errZeroModels      = dbError("indexdb: New requires at least one model")
	errUpgradeBlocked  = dbError("indexdb: upgrade blocked by another open tab of this app; close it and reload")
	errOpen            = dbError("indexdb: database open error")
	errTxFinished      = dbError("indexdb: transaction already committed or rolled back")
	duplicateModelText = "indexdb: duplicate model name "
	deleteFailedText   = "indexdb: could not delete database "
)

type adapter struct {
	dbName string
	db     js.Value
	tables []model.Model

	compiler *compiler

	initDone      chan struct{}
	initOnce      sync.Once
	initCompleted bool

	txLock sync.Mutex // held by the BeginTx transaction running, so two never interleave their writes
}

// Exec implements storage.Executor
func (d *adapter) Exec(query string, args ...any) (storage.Result, error) {
	if len(args) == 0 {
		return storage.Affected(0), fmt.Err("no query passed")
	}
	q, ok := args[0].(storage.Query)
	if !ok {
		return storage.Affected(0), fmt.Err("invalid query type")
	}
	if len(args) < 2 {
		return storage.Affected(0), fmt.Err("missing model argument")
	}
	m, ok := args[1].(model.Model)
	if !ok {
		return storage.Affected(0), fmt.Err("invalid model type")
	}

	affected, err := d.execute(q, m, nil, nil, nil)
	return storage.Affected(affected), err
}

// copyPointers copies each src[i] (a typed pointer, from a Model's own
// Pointers()) into dest[i] (the caller's typed pointer, from Scan's variadic
// args). It exists because a query's read path populates its own throwaway
// Model instance internally (execute→mapResult, keyed off whatever Model was
// threaded through Compile's Plan.Args) — Scan's job is getting that data into
// the pointers the CALLER actually asked for, which are a different set.
func copyPointers(dest, src []any) error {
	if len(dest) != len(src) {
		return fmt.Err("scan destination mismatch")
	}
	for i, srcPtr := range src {
		destPtr := dest[i]
		switch d := destPtr.(type) {
		case *string:
			*d = *(srcPtr.(*string))
		case *int:
			*d = *(srcPtr.(*int))
		case *int64:
			*d = *(srcPtr.(*int64))
		case *float64:
			*d = *(srcPtr.(*float64))
		case *bool:
			*d = *(srcPtr.(*bool))
		case *[]byte:
			*d = *(srcPtr.(*[]byte))
		case *any:
			*d = *(srcPtr.(*any))
		default:
			return fmt.Err("indexdb: unsupported scan destination type", fmt.Sprintf("%T", destPtr))
		}
	}
	return nil
}

// simpleScanner implements storage.Scanner
type simpleScanner struct {
	err error
	m   model.Model // populated by execute() before Scan is called; nil on an error path
}

func (s *simpleScanner) Scan(dest ...any) error {
	if s.err != nil {
		return s.err
	}
	if len(dest) == 0 {
		return nil // matches the "already scanned m by reference" calling style
	}
	if s.m == nil {
		return fmt.Err("indexdb: Scan called on a result with no data")
	}
	return copyPointers(dest, s.m.Pointers())
}

// QueryRow implements storage.Executor
func (d *adapter) QueryRow(query string, args ...any) storage.Scanner {
	if len(args) == 0 {
		return &simpleScanner{err: fmt.Err("no query passed")}
	}
	q, ok := args[0].(storage.Query)
	if !ok {
		return &simpleScanner{err: fmt.Err("invalid query type")}
	}
	if len(args) < 2 {
		return &simpleScanner{err: fmt.Err("missing model argument")}
	}
	m, ok := args[1].(model.Model)
	if !ok {
		return &simpleScanner{err: fmt.Err("invalid model type")}
	}

	_, err := d.execute(q, m, nil, nil, nil)
	return &simpleScanner{err: err, m: m}
}

// simpleRows implements storage.Rows
type simpleRows struct {
	models []model.Model
	values []js.Value
	fields []model.Field
	idx    int
}

func (r *simpleRows) Next() bool {
	count := len(r.models)
	if count == 0 {
		count = len(r.values)
	}
	if r.idx < count {
		r.idx++
		return true
	}
	return false
}

func (r *simpleRows) Scan(dest ...any) error {
	if r.idx == 0 || (r.idx > len(r.models) && r.idx > len(r.values)) {
		return fmt.Err("invalid row cursor")
	}

	if len(r.models) > 0 {
		m := r.models[r.idx-1]
		return copyPointers(dest, m.Pointers())
	}

	val := r.values[r.idx-1]
	if len(r.fields) != len(dest) {
		return fmt.Err("scan destination mismatch with fields")
	}

	for i, field := range r.fields {
		jsVal := val.Get(field.Name)
		destPtr := dest[i]
		if jsVal.IsUndefined() || jsVal.IsNull() {
			// storage contract: a missing value scans as the Go zero value, never the previous row's
			if err := storage.ScanAny(nil, destPtr); err != nil {
				return err
			}
			continue
		}

		switch field.Type.Storage() {
		case model.FieldText, model.FieldRaw:
			if p, ok := destPtr.(*string); ok {
				*p = jsVal.String()
			}
		case model.FieldInt:
			if p, ok := destPtr.(*int64); ok {
				*p = int64(jsVal.Int())
			} else if p, ok := destPtr.(*int); ok {
				*p = jsVal.Int()
			}
		case model.FieldFloat:
			if p, ok := destPtr.(*float64); ok {
				*p = jsVal.Float()
			}
		case model.FieldBool:
			if p, ok := destPtr.(*bool); ok {
				*p = jsVal.Bool()
			}
		case model.FieldBlob:
			if p, ok := destPtr.(*[]byte); ok {
				n := jsVal.Get("length").Int()
				b := make([]byte, n)
				if n > 0 {
					js.CopyBytesToGo(b, jsVal)
				}
				*p = b
			}
		default:
			return fmt.Err("indexdb: unsupported field type", field.Type.Storage().String(), "in column", field.Name)
		}
	}

	return nil
}

func (r *simpleRows) Columns() ([]string, error) {
	cols := make([]string, len(r.fields))
	for i, f := range r.fields {
		cols[i] = f.Name
	}
	return cols, nil
}

func (r *simpleRows) Close() error { return nil }
func (r *simpleRows) Err() error   { return nil }

// Query implements storage.Executor
func (d *adapter) Query(query string, args ...any) (storage.Rows, error) {
	if len(args) == 0 {
		return nil, fmt.Err("no query passed")
	}
	q, ok := args[0].(storage.Query)
	if !ok {
		return nil, fmt.Err("invalid query type")
	}
	if len(args) < 2 {
		return nil, fmt.Err("missing model argument")
	}
	m, ok := args[1].(model.Model)
	if !ok {
		return nil, fmt.Err("invalid model type")
	}

	var models []model.Model
	var values []js.Value
	var factory func() model.Model

	if len(args) > 2 {
		if f, ok := args[2].(func() model.Model); ok {
			factory = f
		}
	}

	var each func(model.Model)
	var eachJS func(js.Value)

	if factory != nil {
		each = func(mdl model.Model) {
			models = append(models, mdl)
		}
	} else {
		eachJS = func(val js.Value) {
			values = append(values, val)
		}
	}

	_, err := d.execute(q, m, factory, each, eachJS)
	if err != nil {
		return nil, err
	}

	return &simpleRows{
		models: models,
		values: values,
		fields: readFields(q, m),
		idx:    0,
	}, nil
}

// readFields is what a read returns, in order: the fields of the columns the query names, or the model's schema
// when it names none. A named column outside the schema is FieldTextSearch, the one text column the framework
// keeps outside every model (orm writes it, crud filters on it).
func readFields(q storage.Query, m model.Model) []model.Field {
	schema := m.Schema()
	if len(q.Columns) == 0 {
		return schema
	}
	out := make([]model.Field, len(q.Columns))
	for i, col := range q.Columns {
		out[i] = model.Field{Name: col, Type: model.Text()}
		for _, f := range schema {
			if f.Name == col {
				out[i] = f
				break
			}
		}
	}
	return out
}

// Close implements storage.Executor
func (d *adapter) Close() error {
	if d.db.Truthy() {
		d.db.Call("close")
	}
	return nil
}

// newAdapter creates a new adapter.
func newAdapter(dbName string) *adapter {
	return &adapter{
		dbName:   dbName,
		db:       js.Value{},
		initDone: make(chan struct{}),
	}
}

// Compiler converts storage queries into engine instructions.
type compiler struct{}

func (c *compiler) Compile(q storage.Query, m model.Model) (storage.Plan, error) {
	if (q.Action == storage.ActionReadOne || q.Action == storage.ActionReadAll) && len(q.Columns) == 0 {
		return storage.Plan{}, storage.ErrReadWithoutColumns
	}
	// Our adapter executes queries directly. We can pass the query and model as args in the plan.
	return storage.Plan{Mode: q.Action, Query: "", Args: []any{q, m}}, nil
}

func (d *adapter) Compile(q storage.Query, m model.Model) (storage.Plan, error) {
	return d.compiler.Compile(q, m)
}

func errDuplicateModel(name string) error {
	return dbError(duplicateModelText + name)
}

// New initializes the IndexedDB database and returns a storage.Conn instance.
func New(name string, models ...model.Model) (storage.Conn, error) {
	if len(models) == 0 {
		return nil, errZeroModels
	}

	// Nested scan, no map: TinyGo's map runtime bloats the wasm binary, and a schema holds a
	// handful of models.
	for i, m := range models {
		for _, prev := range models[:i] {
			if prev.ModelName() == m.ModelName() {
				return nil, errDuplicateModel(m.ModelName())
			}
		}
	}

	adapter := newAdapter(name)
	adapter.compiler = &compiler{}
	err := adapter.initialize(models...)
	if err != nil {
		return nil, err
	}
	return adapter, nil
}

// initialize initializes the IndexedDB database and creates object stores based on the provided structs.
func (d *adapter) initialize(structTables ...model.Model) error {
	d.tables = structTables

	d.initDone = make(chan struct{})

	// Open connection to IndexedDB without version
	req := js.Global().Get("indexedDB").Call("open", d.dbName)

	var errResult error

	onBlocked := js.FuncOf(func(this js.Value, p []js.Value) any {
		errResult = errUpgradeBlocked
		d.initOnce.Do(func() { d.initCompleted = true; close(d.initDone) })
		return nil
	})

	onError := js.FuncOf(func(this js.Value, p []js.Value) any {
		errResult = errOpen
		d.initOnce.Do(func() { d.initCompleted = true; close(d.initDone) })
		return nil
	})

	onUpgradeNeeded := js.FuncOf(func(this js.Value, p []js.Value) any {
		// First creation
		d.db = p[0].Get("target").Get("result")
		for _, m := range d.tables {
			if err := d.createTable(m); err != nil && errResult == nil {
				errResult = err
			}
		}
		return nil
	})

	onSuccess := js.FuncOf(func(this js.Value, p []js.Value) any {
		d.db = p[0].Get("target").Get("result")
		d.db.Set("onversionchange", js.FuncOf(func(this js.Value, args []js.Value) any {
			d.db.Call("close")
			return nil
		}))

		missingStores := false
		storeNames := d.db.Get("objectStoreNames")
		for _, m := range d.tables {
			if !d.tableExistInNames(storeNames, m.ModelName()) {
				missingStores = true
				break
			}
		}

		if missingStores {
			ver := d.db.Get("version").Int()
			d.db.Call("close")

			// reopen with ver+1
			reqUpgrade := js.Global().Get("indexedDB").Call("open", d.dbName, ver+1)

			onUpgradeBlocked := js.FuncOf(func(this js.Value, p []js.Value) any {
				errResult = errUpgradeBlocked
				d.initOnce.Do(func() { d.initCompleted = true; close(d.initDone) })
				return nil
			})
			reqUpgrade.Set("onblocked", onUpgradeBlocked)

			onUpgradeError := js.FuncOf(func(this js.Value, p []js.Value) any {
				errResult = errOpen
				d.initOnce.Do(func() { d.initCompleted = true; close(d.initDone) })
				return nil
			})
			reqUpgrade.Set("onerror", onUpgradeError)

			reqUpgrade.Set("onupgradeneeded", js.FuncOf(func(this js.Value, p []js.Value) any {
				d.db = p[0].Get("target").Get("result")
				storeNames := d.db.Get("objectStoreNames")
				for _, m := range d.tables {
					if !d.tableExistInNames(storeNames, m.ModelName()) {
						if err := d.createTable(m); err != nil && errResult == nil {
							errResult = err
						}
					}
				}
				return nil
			}))

			reqUpgrade.Set("onsuccess", js.FuncOf(func(this js.Value, p []js.Value) any {
				d.db = p[0].Get("target").Get("result")
				d.db.Set("onversionchange", js.FuncOf(func(this js.Value, args []js.Value) any {
					d.db.Call("close")
					return nil
				}))
				d.initOnce.Do(func() { d.initCompleted = true; close(d.initDone) })
				return nil
			}))
		} else {
			d.initOnce.Do(func() { d.initCompleted = true; close(d.initDone) })
		}

		return nil
	})

	// Add event listeners
	req.Set("onblocked", onBlocked)
	req.Set("onerror", onError)
	req.Set("onsuccess", onSuccess)
	req.Set("onupgradeneeded", onUpgradeNeeded)

	// Wait until init is done
	<-d.initDone

	return errResult
}

func (d *adapter) tableExistInNames(names js.Value, name string) bool {
	l := names.Length()
	for i := 0; i < l; i++ {
		if names.Index(i).String() == name {
			return true
		}
	}
	return false
}

// createTable creates an IndexedDB object store from the model's Schema.
func (d *adapter) createTable(m model.Model) error {
	if d.initCompleted {
		return fmt.Err("Dynamic table creation after initialization is not supported in IndexedDB adapter")
	}

	fields := m.Schema()
	tableName := m.ModelName()

	pkName := ""
	for _, f := range fields {
		if f.IsPK() {
			pkName = f.Name
			break
		}
	}
	if pkName == "" {
		return fmt.Err("no primary key found in schema for table", tableName)
	}

	autoIncrement := false
	for _, f := range fields {
		if f.IsAutoInc() {
			autoIncrement = true
			break
		}
	}

	opts := map[string]interface{}{"keyPath": pkName}
	if autoIncrement {
		opts["autoIncrement"] = true
	}
	newStore := d.db.Call("createObjectStore", tableName, opts)

	for _, f := range fields {
		if f.Name == pkName {
			continue
		}
		newStore.Call("createIndex", f.Name, f.Name, map[string]interface{}{"unique": f.IsUnique()})
	}
	return nil
}

// tableExist checks if a table exists in the database
func (d *adapter) tableExist(tableName string) bool {
	if !d.db.Truthy() {
		return false
	}
	// Get the list of object store names from the database
	objectStoreNames := d.db.Get("objectStoreNames")
	length := objectStoreNames.Length()

	// Iterate through the table names and check if the table already exists
	for i := 0; i < length; i++ {
		name := objectStoreNames.Index(i).String()
		if name == tableName {
			return true
		}
	}

	return false
}

// txBoundAdapter is a BeginTx transaction. IndexedDB cannot keep one of its own transactions open while Go waits on
// anything else (WebCrypto, a timer, a read of another module: under goesm the waiting goroutine resumes outside the
// transaction, which no longer accepts requests), so the writes stay here, in order, and Commit stores them all in
// one IndexedDB transaction. Reads inside the transaction see its own writes over what is stored; reads outside it
// see what is stored.
type txBoundAdapter struct {
	*adapter
	pending  []pendingRow
	finished bool // set once Commit or Rollback has run
}

// pendingRow is the last write of one key in the transaction: val is the object to store, js.Undefined() when the
// key is deleted.
type pendingRow struct {
	table string
	key   string // keyText of jsKey
	jsKey js.Value
	val   js.Value
}

// keyText tells keys and indexed values apart by type and value, as IndexedDB compares them.
func keyText(v js.Value) string {
	return v.Type().String() + ":" + js.Global().Get("String").Invoke(v).String()
}

func (t *txBoundAdapter) find(table, key string) *pendingRow {
	for i := range t.pending {
		if t.pending[i].table == table && t.pending[i].key == key {
			return &t.pending[i]
		}
	}
	return nil
}

func (t *txBoundAdapter) set(table string, jsKey, val js.Value) {
	key := keyText(jsKey)
	if p := t.find(table, key); p != nil {
		p.val = val
		return
	}
	t.pending = append(t.pending, pendingRow{table: table, key: key, jsKey: jsKey, val: val})
}

// txTable is one table inside a BeginTx transaction.
type txTable struct {
	t      *txBoundAdapter
	stored directTable
	fields []model.Field
	pk     string
}

func (t *txBoundAdapter) openTx(name string, fields []model.Field) (table, error) {
	if t.finished {
		return nil, errTxFinished
	}
	if err := t.hasStore(name); err != nil {
		return nil, err
	}
	return txTable{t: t, stored: directTable{d: t.adapter, name: name}, fields: fields, pk: pkOf(fields)}, nil
}

func (tt txTable) get(key js.Value) (js.Value, error) {
	if p := tt.t.find(tt.stored.name, keyText(key)); p != nil {
		return p.val, nil
	}
	return tt.stored.get(key)
}

func (tt txTable) each(fn func(val js.Value) bool) error {
	var seen []string
	stopped := false
	err := tt.stored.each(func(val js.Value) bool {
		key := keyText(val.Get(tt.pk))
		seen = append(seen, key)
		if p := tt.t.find(tt.stored.name, key); p != nil {
			if p.val.IsUndefined() {
				return true
			}
			val = p.val
		}
		stopped = !fn(val)
		return !stopped
	})
	if err != nil || stopped {
		return err
	}
	for _, p := range tt.t.pending {
		if p.table != tt.stored.name || p.val.IsUndefined() || contains(seen, p.key) {
			continue
		}
		if !fn(p.val) {
			return nil
		}
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// write checks keys and unique columns at once, as IndexedDB would, and keeps the writes for Commit.
func (tt txTable) write(w writes) error {
	for _, v := range w.adds {
		key := v.Get(tt.pk)
		got, err := tt.get(key)
		if err != nil {
			return err
		}
		if !got.IsUndefined() && !got.IsNull() {
			return storage.Duplicate(fmt.Err(jsConstraintError, tt.stored.name, tt.pk))
		}
		if err := tt.unique(v); err != nil {
			return err
		}
		tt.t.set(tt.stored.name, key, v)
	}
	for _, v := range w.puts {
		if err := tt.unique(v); err != nil {
			return err
		}
		tt.t.set(tt.stored.name, v.Get(tt.pk), v)
	}
	for _, k := range w.dels {
		tt.t.set(tt.stored.name, k, js.Undefined())
	}
	return nil
}

// unique answers storage.Duplicate when another row of the table, stored or written in this transaction, already
// holds a value of a unique column of v.
func (tt txTable) unique(v js.Value) error {
	own := keyText(v.Get(tt.pk))
	for _, f := range tt.fields {
		if !f.IsUnique() || f.Name == tt.pk {
			continue
		}
		val := v.Get(f.Name)
		if val.IsUndefined() || val.IsNull() {
			continue
		}
		want := keyText(val)
		for _, p := range tt.t.pending {
			if p.table == tt.stored.name && p.key != own && !p.val.IsUndefined() && keyText(p.val.Get(f.Name)) == want {
				return storage.Duplicate(fmt.Err(jsConstraintError, tt.stored.name, f.Name))
			}
		}
		store, err := tt.t.getStore(tt.stored.name, modeRead)
		if err != nil {
			return err
		}
		holder, err := await.Request(store.Call("index", f.Name).Call("getKey", val))
		if err != nil {
			return err
		}
		if holder.IsUndefined() || keyText(holder) == own {
			continue
		}
		if p := tt.t.find(tt.stored.name, keyText(holder)); p != nil && (p.val.IsUndefined() || keyText(p.val.Get(f.Name)) != want) {
			continue // that row leaves the value in this transaction
		}
		return storage.Duplicate(fmt.Err(jsConstraintError, tt.stored.name, f.Name))
	}
	return nil
}

func (t *txBoundAdapter) Exec(query string, args ...any) (storage.Result, error) {
	if len(args) == 0 {
		return storage.Affected(0), fmt.Err("no query passed")
	}
	q, ok := args[0].(storage.Query)
	if !ok {
		return storage.Affected(0), fmt.Err("invalid query type")
	}
	if len(args) < 2 {
		return storage.Affected(0), fmt.Err("missing model argument")
	}
	m, ok := args[1].(model.Model)
	if !ok {
		return storage.Affected(0), fmt.Err("invalid model type")
	}

	affected, err := t.executeWithTable(t.openTx, q, m, nil, nil, nil)
	return storage.Affected(affected), err
}

func (t *txBoundAdapter) QueryRow(query string, args ...any) storage.Scanner {
	if len(args) == 0 {
		return &simpleScanner{err: fmt.Err("no query passed")}
	}
	q, ok := args[0].(storage.Query)
	if !ok {
		return &simpleScanner{err: fmt.Err("invalid query type")}
	}
	if len(args) < 2 {
		return &simpleScanner{err: fmt.Err("missing model argument")}
	}
	m, ok := args[1].(model.Model)
	if !ok {
		return &simpleScanner{err: fmt.Err("invalid model type")}
	}

	_, err := t.executeWithTable(t.openTx, q, m, nil, nil, nil)
	return &simpleScanner{err: err, m: m}
}

func (t *txBoundAdapter) Query(query string, args ...any) (storage.Rows, error) {
	if len(args) == 0 {
		return nil, fmt.Err("no query passed")
	}
	q, ok := args[0].(storage.Query)
	if !ok {
		return nil, fmt.Err("invalid query type")
	}
	if len(args) < 2 {
		return nil, fmt.Err("missing model argument")
	}
	m, ok := args[1].(model.Model)
	if !ok {
		return nil, fmt.Err("invalid model type")
	}

	var models []model.Model
	var values []js.Value
	var factory func() model.Model

	if len(args) > 2 {
		if f, ok := args[2].(func() model.Model); ok {
			factory = f
		}
	}

	var each func(model.Model)
	var eachJS func(js.Value)

	if factory != nil {
		each = func(mdl model.Model) {
			models = append(models, mdl)
		}
	} else {
		eachJS = func(val js.Value) {
			values = append(values, val)
		}
	}

	_, err := t.executeWithTable(t.openTx, q, m, factory, each, eachJS)
	if err != nil {
		return nil, err
	}

	return &simpleRows{
		models: models,
		values: values,
		fields: m.Schema(),
		idx:    0,
	}, nil
}

// BeginTx starts a transaction over every table of the database. It waits while another transaction of this
// connection runs; reads and writes outside it go on meanwhile and do not see its writes until Commit.
func (d *adapter) BeginTx() (storage.TxBoundExecutor, error) {
	if !d.db.Truthy() {
		return nil, fmt.Err("Database not initialized")
	}
	d.txLock.Lock()
	return &txBoundAdapter{adapter: d}, nil
}

// Commit stores every write of the transaction in one IndexedDB transaction: all of them or none. It is a no-op
// once the transaction finished (storage.TxBoundExecutor).
func (t *txBoundAdapter) Commit() error {
	if t.finished {
		return nil
	}
	t.finished = true
	defer t.txLock.Unlock()
	var list []tableWrite
	for _, p := range t.pending {
		i := 0
		for i < len(list) && list[i].table != p.table {
			i++
		}
		if i == len(list) {
			list = append(list, tableWrite{table: p.table})
		}
		if p.val.IsUndefined() {
			list[i].w.dels = append(list[i].w.dels, p.jsKey)
		} else {
			list[i].w.puts = append(list[i].w.puts, p.val)
		}
	}
	return t.apply(list)
}

// Rollback drops the writes of the transaction; nothing reached IndexedDB. It is a no-op once the transaction
// finished, so `defer tx.Rollback()` right after BeginTx is always correct (storage.TxBoundExecutor).
func (t *txBoundAdapter) Rollback() error {
	if t.finished {
		return nil
	}
	t.finished = true
	t.pending = nil
	t.txLock.Unlock()
	return nil
}

var _ storage.Conn = (*adapter)(nil)
var _ storage.TxExecutor = (*adapter)(nil)
var _ storage.TxBoundExecutor = (*txBoundAdapter)(nil)
