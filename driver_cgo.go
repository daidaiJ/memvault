//go:build cgo && !lius

package main

import (
	"net/url"
	"strconv"

	_ "github.com/mattn/go-sqlite3"
)

const driverName = "sqlite3"

const backend = "cgo"

// mattn takes pragmas as _txlock/_journal/_cache_size/_mmap_size query
// parameters, not as _pragma() calls; the generic DSN would leave the database
// in rollback-journal mode with the default 2 MiB cache.
func dsnPragmas(cacheMiB, mmapMiB int, readonly bool) string {
	q := url.Values{}
	q.Set("_busy_timeout", "5000")
	q.Set("_journal_mode", "WAL")
	q.Set("_wal_autocheckpoint", "8000")
	q.Set("_cache_size", strconv.Itoa(-cacheMiB*1024))
	q.Set("_mmap_size", strconv.Itoa(mmapMiB*1048576))
	if readonly {
		q.Set("mode", "ro")
	}
	return q.Encode()
}
