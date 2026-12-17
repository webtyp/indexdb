package frontend

import (
	"syscall/js"

	"webtyp.com/await"
	"webtyp.com/fmt"
	"webtyp.com/model"
	"webtyp.com/storage"
)

// IndexedDB transaction modes.
const (
	modeRead  = "readonly"
	modeWrite = "readwrite"
)

// processCursorRequest handles an IndexedDB cursor request (openCursor).
// It iterates over the cursor and calls the provided callback for each item.
func processCursorRequest(req js.Value, onNext func(cursor js.Value) bool) error {
	done := make(chan struct{})
	var err error

	// The same success callback runs for every step: 'continue' fires another success event on the same request.
	var onSuccess js.Func
	onSuccess = js.FuncOf(func(this js.Value, args []js.Value) any {
		cursor := req.Get("result")
		if !cursor.Truthy() {
			close(done)
			return nil
		}
		if onNext(cursor) {
			cursor.Call("continue")
		} else {
			close(done)
		}
		return nil
	})
	defer onSuccess.Release()

	onError := js.FuncOf(func(this js.Value, args []js.Value) any {
		errVal := req.Get("error")
		errMsg := "Unknown IndexedDB cursor error"
		if errVal.Truthy() {
			errMsg = errVal.Get("message").String()
		}
		err = fmt.Err("IndexedDB cursor failed:", errMsg)
		select {
		case <-done:
		default:
			close(done)
		}
		return nil
	})
	defer onError.Release()

	req.Call("addEventListener", "success", onSuccess)
	req.Call("addEventListener", "error", onError)

	<-done
	return err
}

// getStore opens a transaction of its own on tableName and answers its object store. mode is modeRead or modeWrite.
func (d *adapter) getStore(tableName string, mode string) (js.Value, error) {
	if err := d.hasStore(tableName); err != nil {
		return js.Value{}, err
	}
	tx := d.db.Call("transaction", tableName, mode)
	if !tx.Truthy() {
		return js.Value{}, fmt.Err("Failed to create transaction for table", tableName)
	}
	store := tx.Call("objectStore", tableName)
	if !store.Truthy() {
		return js.Value{}, fmt.Err("Failed to get object store for table", tableName)
	}
	return store, nil
}

// hasStore checks the object store exists before any transaction names it: transaction() with an unknown store
// throws a NotFoundError, which is unrecoverable under TinyGo wasm (no recover() on this target).
func (d *adapter) hasStore(tableName string) error {
	if !d.db.Truthy() {
		return fmt.Err("Database not initialized")
	}
	storeNames := d.db.Get("objectStoreNames")
	if !storeNames.Truthy() || !storeNames.Call("contains", tableName).Bool() {
		return fmt.Err("Object store", tableName, "not found")
	}
	return nil
}

// directTable is a table outside BeginTx: each read runs in a transaction of its own, each write in one
// transaction that holds every change of that operation.
type directTable struct {
	d    *adapter
	name string
}

func (d *adapter) openDirect(name string, _ []model.Field) (table, error) {
	if err := d.hasStore(name); err != nil {
		return nil, err
	}
	return directTable{d: d, name: name}, nil
}

func (t directTable) get(key js.Value) (js.Value, error) {
	store, err := t.d.getStore(t.name, modeRead)
	if err != nil {
		return js.Value{}, err
	}
	return await.Request(store.Call("get", key))
}

func (t directTable) each(fn func(val js.Value) bool) error {
	store, err := t.d.getStore(t.name, modeRead)
	if err != nil {
		return err
	}
	return processCursorRequest(store.Call("openCursor"), func(cursor js.Value) bool { return fn(cursor.Get("value")) })
}

func (t directTable) write(w writes) error {
	return t.d.apply([]tableWrite{{table: t.name, w: w}})
}

// tableWrite is one table's writes inside apply.
type tableWrite struct {
	table string
	w     writes
}

// apply runs every write in ONE IndexedDB transaction, all requests issued at once with nothing awaited between
// them (a transaction only accepts requests while it is active), then waits for the transaction to end: either all
// of them are stored or none. A broken key or unique index is a storage.Duplicate.
func (d *adapter) apply(list []tableWrite) error {
	names := js.Global().Get("Array").New()
	for _, tw := range list {
		if err := d.hasStore(tw.table); err != nil {
			return err
		}
		names.Call("push", tw.table)
	}
	if names.Length() == 0 {
		return nil
	}
	tx := d.db.Call("transaction", names, modeWrite)
	if !tx.Truthy() {
		return fmt.Err("Failed to create transaction")
	}
	done := make(chan error, 1)
	end := func(err error) {
		select {
		case done <- err:
		default:
		}
	}
	onComplete := js.FuncOf(func(this js.Value, args []js.Value) any { end(nil); return nil })
	defer onComplete.Release()
	onAbort := js.FuncOf(func(this js.Value, args []js.Value) any { end(txError(tx)); return nil })
	defer onAbort.Release()
	tx.Call("addEventListener", "complete", onComplete)
	tx.Call("addEventListener", "abort", onAbort)

	for _, tw := range list {
		store := tx.Call("objectStore", tw.table)
		for _, v := range tw.w.adds {
			store.Call("add", v)
		}
		for _, v := range tw.w.puts {
			store.Call("put", v)
		}
		for _, k := range tw.w.dels {
			store.Call("delete", k)
		}
	}
	if commit := tx.Get("commit"); commit.Truthy() {
		tx.Call("commit")
	}
	return <-done
}

// txError is why tx aborted: a broken key or unique index is a storage.Duplicate.
func txError(tx js.Value) error {
	msg := "indexdb tx aborted"
	if e := tx.Get("error"); e.Truthy() {
		msg = e.Get("name").String() + ": " + e.Get("message").String()
	}
	err := fmt.Err(msg)
	if isConstraintError(msg) {
		return storage.Duplicate(err)
	}
	return err
}
