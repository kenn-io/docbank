//go:build cgo && !windows

package mattn

import vecext "github.com/asg017/sqlite-vec-go-bindings/cgo"

// autoLoadSQLiteVec makes every SQLite connection opened after it load
// sqlite-vec. Auto extensions are process-wide.
//
// The binding compiles sqlite-vec against the system's sqlite3.h. Other
// modules in the same binary, such as Kata's vector driver, use this binding
// too, so it must be the only copy of sqlite-vec's C symbols here.
func autoLoadSQLiteVec() error {
	vecext.Auto()
	return nil
}
