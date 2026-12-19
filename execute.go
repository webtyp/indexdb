
package indexdb

import (
	"bytes"
	"sort"
	"webtyp.com/js"

	"webtyp.com/jsvalue"

	"webtyp.com/fmt"
	"webtyp.com/model"
	"webtyp.com/storage"
)

// What IndexedDB reports when a key or a unique index is violated; an error that contains either is a storage.Duplicate.
const (
	jsConstraintError = "ConstraintError"
	jsKeyExists       = "Key already exists"
	jsUniquenessReq   = "uniqueness requirements"
)

// table is one object store as an operation sees it: on its own (directTable) or inside a BeginTx transaction
// (txTable). Every read and write of execute goes through it, so both see the same rules.
type table interface {
	// get answers the stored object of key, js.Undefined() when there is none.
	get(key js.Value) (js.Value, error)
	// each calls fn with every stored object until fn answers false.
	each(fn func(val js.Value) bool) error
	// write applies the writes together: all of them or none.
	write(w writes) error
}

// writes are the changes one operation makes to one table.
type writes struct {
	adds []js.Value // new objects: a key already stored is a storage.Duplicate
	puts []js.Value // objects that replace the stored one of the same key
	dels []js.Value // keys to remove
}

// tableOpener answers the table an operation on name works with; fields is the table's schema.
type tableOpener func(name string, fields []model.Field) (table, error)

func (d *adapter) executeWithTable(open tableOpener, q storage.Query, m model.Model, factory func() model.Model, each func(model.Model), eachJS func(js.Value)) (int64, error) {
	t, err := open(q.Table, m.Schema())
	if err != nil {
		return 0, err
	}
	switch q.Action {
	case storage.ActionCreate:
		return create(t, q)
	case storage.ActionUpdate:
		return update(t, q, m)
	case storage.ActionDelete:
		return remove(t, q, m)
	case storage.ActionReadOne:
		return 0, readOne(t, q, m)
	case storage.ActionReadAll:
		return 0, readAll(t, q, factory, each, eachJS)
	default:
		return 0, fmt.Err("Action not implemented")
	}
}

// execute implements storage.Adapter for IndexDB.
func (d *adapter) execute(q storage.Query, m model.Model, factory func() model.Model, each func(model.Model), eachJS func(js.Value)) (int64, error) {
	return d.executeWithTable(d.openDirect, q, m, factory, each, eachJS)
}

// toJSValue converts a Go column value into a JS value safe to hand to
// IndexedDB. It exists because js.ValueOf PANICS on []byte, and a panic
// under TinyGo wasm is unrecoverable (no recover() on this target) — so
// every value crossing the boundary is converted here, never implicitly.
func toJSValue(v any) (js.Value, error) {
	switch x := v.(type) {
	case []byte:
		// Structured clone stores a Uint8Array as binary: no JSON, no base64.
		arr := js.Global().Get("Uint8Array").New(len(x))
		if len(x) > 0 {
			js.CopyBytesToJS(arr, x)
		}
		return arr, nil
	case string, int, int64, float64, bool, nil:
		return js.ValueOf(x), nil
	default:
		return js.Value{}, fmt.Err("indexdb: unsupported column type", fmt.Sprintf("%T", v))
	}
}

// pkOf is the name of the primary key field: the object store's keyPath.
func pkOf(fields []model.Field) string {
	for _, f := range fields {
		if f.IsPK() {
			return f.Name
		}
	}
	return ""
}

// byKey answers the key of the single "pk = value" condition of q, ok false when q filters otherwise.
func byKey(q storage.Query, pk string) (js.Value, bool, error) {
	if len(q.Conditions) != 1 || q.Conditions[0].Operator() != "=" || q.Conditions[0].Field() != pk {
		return js.Value{}, false, nil
	}
	key, err := toJSValue(q.Conditions[0].Value())
	return key, err == nil, err
}

func isConstraintError(msg string) bool {
	return containsSubstring(msg, jsConstraintError) || containsSubstring(msg, jsKeyExists) || containsSubstring(msg, jsUniquenessReq)
}

func create(t table, q storage.Query) (int64, error) {
	data := js.Global().Get("Object").New()
	for i, col := range q.Columns {
		jsVal, err := toJSValue(q.Values[i])
		if err != nil {
			return 0, err
		}
		data.Set(col, jsVal)
	}
	if err := t.write(writes{adds: []js.Value{data}}); err != nil {
		return 0, err
	}
	return 1, nil
}

// updated is stored with the columns of q overlaid: a column q does not name keeps its value, and an empty
// primary key in q never replaces the stored one.
func updated(stored js.Value, q storage.Query, fields []model.Field, pk string) (js.Value, error) {
	data, err := copyStored(stored, fields)
	if err != nil {
		return js.Value{}, err
	}
	for i, col := range q.Columns {
		if col == pk {
			newVal := q.Values[i]
			if newVal == "" || newVal == nil || newVal == int(0) || newVal == int64(0) || newVal == float64(0) {
				continue
			}
		}
		jsVal, err := toJSValue(q.Values[i])
		if err != nil {
			return js.Value{}, err
		}
		data.Set(col, jsVal)
	}
	return data, nil
}

// matching answers the stored objects q selects: by key when q filters by the primary key alone, else by scanning.
func matching(t table, q storage.Query, pk string) ([]js.Value, error) {
	key, ok, err := byKey(q, pk)
	if err != nil {
		return nil, err
	}
	if ok {
		val, err := t.get(key)
		if err != nil {
			return nil, err
		}
		if val.IsUndefined() || val.IsNull() {
			return nil, nil
		}
		return []js.Value{val}, nil
	}
	var out []js.Value
	var condErr error
	err = t.each(func(val js.Value) bool {
		match, err := checkConditions(val, q.Conditions)
		if err != nil {
			condErr = err
			return false
		}
		if match {
			out = append(out, val)
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	return out, condErr
}

func update(t table, q storage.Query, m model.Model) (int64, error) {
	fields := m.Schema()
	pk := pkOf(fields)
	found, err := matching(t, q, pk)
	if err != nil || len(found) == 0 {
		return 0, err
	}
	var w writes
	for _, val := range found {
		data, err := updated(val, q, fields, pk)
		if err != nil {
			return 0, err
		}
		w.puts = append(w.puts, data)
	}
	if err := t.write(w); err != nil {
		return 0, err
	}
	return int64(len(found)), nil
}

func remove(t table, q storage.Query, m model.Model) (int64, error) {
	pk := pkOf(m.Schema())
	found, err := matching(t, q, pk)
	if err != nil || len(found) == 0 {
		return 0, err
	}
	var w writes
	for _, val := range found {
		w.dels = append(w.dels, val.Get(pk))
	}
	if err := t.write(w); err != nil {
		return 0, err
	}
	return int64(len(found)), nil
}

func readOne(t table, q storage.Query, m model.Model) error {
	pk := pkOf(m.Schema())
	if key, ok, err := byKey(q, pk); err == nil && ok {
		if val, err := t.get(key); err == nil && !val.IsUndefined() && !val.IsNull() {
			return mapResult(val, m)
		}
		// If not found by key, fall back to scanning.
	}
	var found bool
	var condErr error
	err := t.each(func(val js.Value) bool {
		match, err := checkConditions(val, q.Conditions)
		if err != nil {
			condErr = err
			return false
		}
		if match {
			condErr = mapResult(val, m)
			found = true
			return false
		}
		return true
	})
	if err != nil {
		return err
	}
	if condErr != nil {
		return condErr
	}
	if !found {
		return storage.ErrNoRows
	}
	return nil
}

type matchedItem struct {
	model model.Model
	val   js.Value
}

func readAll(t table, q storage.Query, factory func() model.Model, each func(model.Model), eachJS func(js.Value)) error {
	var matched []matchedItem
	var condErr error

	err := t.each(func(val js.Value) bool {
		match, err := checkConditions(val, q.Conditions)
		if err != nil {
			condErr = err
			return false
		}
		if match {
			var newItem model.Model
			if factory != nil {
				newItem = factory()
				if newItem != nil {
					if err := mapResult(val, newItem); err != nil {
						condErr = err
						return true
					}
				}
			}
			matched = append(matched, matchedItem{model: newItem, val: val})
		}
		return true
	})
	if err != nil {
		return err
	}
	if condErr != nil {
		return condErr
	}

	// Apply OrderBy
	if len(q.OrderBy) > 0 {
		var sample model.Model
		if factory != nil {
			sample = factory()
		} else if len(matched) > 0 {
			sample = matched[0].model
		}
		if sample != nil {
			for _, f := range sample.Schema() {
				for _, order := range q.OrderBy {
					if f.Name == order.Column() {
						switch f.Type.Storage() {
						case model.FieldBlob:
							return fmt.Err("indexdb: order by blob column not supported")
						}
					}
				}
			}
		}
		for _, order := range q.OrderBy {
			col := order.Column()
			for _, item := range matched {
				jsVal := item.val.Get(col)
				if jsVal.Type() == js.TypeObject && !jsVal.IsNull() && !jsVal.Get("length").IsUndefined() {
					return fmt.Err("indexdb: order by blob column not supported")
				}
			}
		}

		sort.Slice(matched, func(i, j int) bool {
			for _, order := range q.OrderBy {
				col := order.Column()
				jsA := matched[i].val.Get(col)
				jsB := matched[j].val.Get(col)

				// Compare jsA and jsB
				switch jsA.Type() {
				case js.TypeString:
					strA := jsA.String()
					strB := jsB.String()
					if strA != strB {
						if order.Dir() == "DESC" {
							return strA > strB
						}
						return strA < strB
					}
				case js.TypeNumber:
					numA := jsA.Float()
					numB := jsB.Float()
					if numA != numB {
						if order.Dir() == "DESC" {
							return numA > numB
						}
						return numA < numB
					}
				case js.TypeBoolean:
					boolA := jsA.Bool()
					boolB := jsB.Bool()
					if boolA != boolB {
						if order.Dir() == "DESC" {
							return boolA && !boolB
						}
						return !boolA && boolB
					}
				}
			}
			return false
		})
	}

	// Apply Offset and Limit
	start := q.Offset
	if start < 0 {
		start = 0
	}
	if start > len(matched) {
		start = len(matched)
	}

	end := len(matched)
	if q.Limit > 0 {
		end = start + q.Limit
		if end > len(matched) {
			end = len(matched)
		}
	}

	sliced := matched[start:end]

	// Output results
	for _, item := range sliced {
		if each != nil {
			each(item.model)
		} else if eachJS != nil {
			eachJS(item.val)
		}
	}

	return nil
}

// mapResult maps a JS value to a Model's pointers
func mapResult(val js.Value, m model.Model) error {
	fields := m.Schema()
	ptrs := m.Pointers()

	for i, field := range fields {
		jsVal := val.Get(field.Name)
		if jsVal.IsUndefined() || jsVal.IsNull() {
			// storage contract: a missing value scans as the Go zero value, never what the model held before
			if err := storage.ScanAny(nil, ptrs[i]); err != nil {
				return err
			}
			continue
		}

		if err := jsvalue.ScanValue(jsVal, ptrs[i]); err != nil {
			return err
		}
	}
	return nil
}

// checkConditions checks a slice of conditions sequentially
func checkConditions(val js.Value, conditions []storage.Condition) (bool, error) {
	if len(conditions) == 0 {
		return true, nil
	}

	cond := conditions[0]
	fieldVal := val.Get(cond.Field())
	match, err := checkCondition(fieldVal, cond)
	if err != nil {
		return false, err
	}

	for i := 1; i < len(conditions); i++ {
		cond = conditions[i]
		fieldVal = val.Get(cond.Field())
		condMatch, err := checkCondition(fieldVal, cond)
		if err != nil {
			return false, err
		}
		if cond.Logic() == "OR" {
			match = match || condMatch
		} else {
			match = match && condMatch
		}
	}

	return match, nil
}

// checkCondition checks if a JS value satisfies a condition
func checkCondition(val js.Value, cond storage.Condition) (bool, error) {
	// A Uint8Array is an object, so scalar comparisons below cannot apply.
	// Blobs support equality and inequality only — never <, >, LIKE, ILIKE or IN.
	if val.Type() == js.TypeObject && !val.IsNull() {
		lenProp := val.Get("length")
		if !lenProp.IsUndefined() {
			condVal := cond.Value()
			var b2 []byte
			switch cv := condVal.(type) {
			case []byte:
				b2 = cv
			case nil:
				b2 = nil
			default:
				return false, fmt.Err("indexdb: invalid condition value for blob column")
			}

			n := lenProp.Int()
			b1 := make([]byte, n)
			if n > 0 {
				js.CopyBytesToGo(b1, val)
			}

			switch cond.Operator() {
			case "=":
				return bytes.Equal(b1, b2), nil
			case "!=":
				return !bytes.Equal(b1, b2), nil
			default:
				return false, fmt.Err("indexdb: operator", cond.Operator(), "not supported on blob column")
			}
		}
	}

	var goVal any
	switch val.Type() {
	case js.TypeString:
		goVal = val.String()
	case js.TypeNumber:
		goVal = val.Float()
	case js.TypeBoolean:
		goVal = val.Bool()
	default:
		return false, nil
	}

	condVal := cond.Value()

	switch cond.Operator() {
	case "=":
		return compareAny(goVal, condVal), nil
	case "!=":
		return !compareAny(goVal, condVal), nil
	case "IN":
		return valueInList(goVal, condVal), nil
	case "LIKE":
		sVal, okS := goVal.(string)
		patVal, okP := condVal.(string)
		if okS && okP {
			return matchLike(sVal, patVal), nil
		}
		return false, nil
	case "ILIKE":
		sVal, okS := goVal.(string)
		patVal, okP := condVal.(string)
		if okS && okP {
			return matchLike(fmt.ToLower(sVal), fmt.ToLower(patVal)), nil
		}
		return false, nil
	case ">":
		if v1, ok := goVal.(float64); ok {
			if v2, ok := condVal.(float64); ok {
				return v1 > v2, nil
			}
			if v2, ok := condVal.(int); ok {
				return v1 > float64(v2), nil
			}
			if v2, ok := condVal.(int64); ok {
				return v1 > float64(v2), nil
			}
		} else if v1, ok := goVal.(string); ok {
			if v2, ok := condVal.(string); ok {
				return v1 > v2, nil
			}
		}
	case ">=":
		if v1, ok := goVal.(float64); ok {
			if v2, ok := condVal.(float64); ok {
				return v1 >= v2, nil
			}
			if v2, ok := condVal.(int); ok {
				return v1 >= float64(v2), nil
			}
			if v2, ok := condVal.(int64); ok {
				return v1 >= float64(v2), nil
			}
		} else if v1, ok := goVal.(string); ok {
			if v2, ok := condVal.(string); ok {
				return v1 >= v2, nil
			}
		}
	case "<":
		if v1, ok := goVal.(float64); ok {
			if v2, ok := condVal.(float64); ok {
				return v1 < v2, nil
			}
			if v2, ok := condVal.(int); ok {
				return v1 < float64(v2), nil
			}
			if v2, ok := condVal.(int64); ok {
				return v1 < float64(v2), nil
			}
		} else if v1, ok := goVal.(string); ok {
			if v2, ok := condVal.(string); ok {
				return v1 < v2, nil
			}
		}
	case "<=":
		if v1, ok := goVal.(float64); ok {
			if v2, ok := condVal.(float64); ok {
				return v1 <= v2, nil
			}
			if v2, ok := condVal.(int); ok {
				return v1 <= float64(v2), nil
			}
			if v2, ok := condVal.(int64); ok {
				return v1 <= float64(v2), nil
			}
		} else if v1, ok := goVal.(string); ok {
			if v2, ok := condVal.(string); ok {
				return v1 <= v2, nil
			}
		}
	}

	return false, nil
}

func compareAny(a, b any) bool {
	if a == b {
		return true
	}
	var fA, fB float64
	var okA, okB bool
	switch v := a.(type) {
	case float64:
		fA, okA = v, true
	case int64:
		fA, okA = float64(v), true
	case int:
		fA, okA = float64(v), true
	}
	switch v := b.(type) {
	case float64:
		fB, okB = v, true
	case int64:
		fB, okB = float64(v), true
	case int:
		fB, okB = float64(v), true
	}
	if okA && okB {
		return fA == fB
	}
	return false
}

func valueInList(goVal any, list any) bool {
	switch l := list.(type) {
	case []any:
		for _, item := range l {
			if compareAny(goVal, item) {
				return true
			}
		}
	case []string:
		for _, item := range l {
			if compareAny(goVal, item) {
				return true
			}
		}
	case []int64:
		for _, item := range l {
			if compareAny(goVal, item) {
				return true
			}
		}
	case []int:
		for _, item := range l {
			if compareAny(goVal, item) {
				return true
			}
		}
	case []float64:
		for _, item := range l {
			if compareAny(goVal, item) {
				return true
			}
		}
	}
	return false
}

func matchLike(s, pattern string) bool {
	if len(pattern) == 0 {
		return s == ""
	}
	if pattern == "%" {
		return true
	}

	hasPrefixWildcard := pattern[0] == '%'
	hasSuffixWildcard := pattern[len(pattern)-1] == '%'

	cleanPattern := pattern
	if hasPrefixWildcard {
		cleanPattern = cleanPattern[1:]
	}
	if hasSuffixWildcard {
		cleanPattern = cleanPattern[:len(cleanPattern)-1]
	}

	if hasPrefixWildcard && hasSuffixWildcard {
		return containsSubstring(s, cleanPattern)
	}
	if hasPrefixWildcard {
		return hasSuffix(s, cleanPattern)
	}
	if hasSuffixWildcard {
		return hasPrefix(s, cleanPattern)
	}
	return s == pattern
}

func containsSubstring(s, sub string) bool {
	if len(sub) == 0 {
		return true
	}
	if len(s) < len(sub) {
		return false
	}
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func hasPrefix(s, prefix string) bool {
	return len(s) >= len(prefix) && s[:len(prefix)] == prefix
}

func hasSuffix(s, suffix string) bool {
	return len(s) >= len(suffix) && s[len(s)-len(suffix):] == suffix
}

// copyStored copies a stored object into a new one, each schema field with its Go type, plus model.FieldTextSearch:
// an update then overlays the columns it names, so a column it does not name keeps its value.
func copyStored(val js.Value, fields []model.Field) (js.Value, error) {
	data := js.Global().Get("Object").New()
	for _, f := range fields {
		jsVal := val.Get(f.Name)
		if jsVal.IsUndefined() || jsVal.IsNull() {
			continue
		}
		switch f.Type.Storage() {
		case model.FieldText, model.FieldRaw:
			data.Set(f.Name, jsVal.String())
		case model.FieldInt:
			data.Set(f.Name, int64(jsVal.Int()))
		case model.FieldFloat:
			data.Set(f.Name, jsVal.Float())
		case model.FieldBool:
			data.Set(f.Name, jsVal.Bool())
		case model.FieldBlob:
			n := jsVal.Get("length").Int()
			b := make([]byte, n)
			if n > 0 {
				js.CopyBytesToGo(b, jsVal)
			}
			arr, err := toJSValue(b)
			if err != nil {
				return js.Value{}, err
			}
			data.Set(f.Name, arr)
		default:
			return js.Value{}, fmt.Err("indexdb: unsupported field type", f.Type.Storage().String(), "in column", f.Name)
		}
	}
	if ts := val.Get(model.FieldTextSearch); !ts.IsUndefined() && !ts.IsNull() {
		data.Set(model.FieldTextSearch, ts.String())
	}
	return data, nil
}
