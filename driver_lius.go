//go:build lius

package main

import (
	"strconv"

	_ "github.com/liustack/sqlite"
)

const driverName = "sqlite"

const backend = "liustack"

// liustack and modernc both take pragmas as _pragma=name(value) pairs.
func dsnPragmas(cacheMiB, mmapMiB int, readonly bool) string {
	s := "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(8000)" +
		"&_pragma=cache_size(-" + strconv.Itoa(cacheMiB*1024) + ")" +
		"&_pragma=mmap_size(" + strconv.Itoa(mmapMiB*1048576) + ")"
	if readonly {
		s += "&mode=ro"
	}
	return s
}
