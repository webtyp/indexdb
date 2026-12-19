
package indexdb

import (
	"webtyp.com/js"

	"webtyp.com/await"
)

// Delete removes the IndexedDB database name and everything in it; deleting one that does not exist is not an error.
// Close every Conn of name first: the browser waits for open connections before deleting.
//
//	err := indexdb.Delete("mjosefa-cms-42")
func Delete(name string) error {
	req := js.Global().Get("indexedDB").Call("deleteDatabase", name)
	if _, err := await.Request(req); err != nil {
		return dbError(deleteFailedText + name + ": " + err.Error())
	}
	return nil
}
