//go:build !cgo

package main

// SQLite needs a C compiler. Without one Go would build a server that has no database.
var _ = install_TDM_GCC_and_put_it_on_PATH_then_build_again
