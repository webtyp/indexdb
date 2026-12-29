// Package indexdb is the module of the browser's storage driver: IndexedDB as a storage.Conn lives in
// webtyp.com/indexdb (browser only, it imports syscall/js), and the app's browser main is the one place that
// imports it:
//
//	import indexdb "webtyp.com/indexdb"
//	conn, err := indexdb.New(name, models...)
package indexdb
