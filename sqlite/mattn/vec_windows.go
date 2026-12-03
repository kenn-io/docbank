//go:build cgo

package mattn

/*
// sqlite-vec_windows.c and sqlite-vec.h are sqlite-vec v0.1.6 (MIT OR
// Apache-2.0), unchanged from https://github.com/asg017/sqlite-vec apart from
// the file name. sqlite3.h is the SQLite header that mattn/go-sqlite3 compiles
// into this binary. Windows toolchains have no system sqlite3.h, which the
// asg017 binding used on other platforms needs, so Windows builds compile
// sqlite-vec here against that header. Kata's sqlite-vec driver is also
// excluded on Windows, so this is the binary's only copy.
//
// SQLITE_CORE links sqlite-vec to mattn/go-sqlite3's SQLite symbols instead of
// an extension API table. SQLITE_VEC_STATIC keeps sqlite3_vec_init out of the
// executable's export table.
#cgo CFLAGS: -DSQLITE_CORE -DSQLITE_VEC_STATIC
#include "sqlite-vec.h"

static int docbank_auto_load_sqlite_vec(void) {
	return sqlite3_auto_extension((void (*)(void))sqlite3_vec_init);
}
*/
import "C"

import "fmt"

// autoLoadSQLiteVec makes every SQLite connection opened after it load
// sqlite-vec. Auto extensions are process-wide.
func autoLoadSQLiteVec() error {
	if rc := C.docbank_auto_load_sqlite_vec(); rc != 0 {
		return fmt.Errorf("registering sqlite-vec: sqlite3_auto_extension returned %d", rc)
	}
	return nil
}
