//go:build !cgo && !lius

package main

import (
	"strconv"

	_ "modernc.org/sqlite"
)

const driverName = "sqlite"

const backend = "purego"

// modernc accepts the same _pragma=name(value) form as liustack.
func dsnPragmas(cacheMiB, mmapMiB int, readonly bool) string {
	s := "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(8000)" +
		"&_pragma=cache_size(-" + strconv.Itoa(cacheMiB*1024) + ")" +
		"&_pragma=mmap_size(" + strconv.Itoa(mmapMiB*1048576) + ")"
	if readonly {
		s += "&mode=ro"
	}
	return s
}
