package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const version = "0.1.3"

type Tenant struct {
	Name   string `json:"name"`
	KeySHA string `json:"key_sha256"`
	Note   string `json:"note"`
	Quota  struct {
		MaxActive int   `json:"max_active"`
		MaxBytes  int64 `json:"max_bytes"`
	} `json:"quota"`
}

type Catalog struct {
	db *sql.DB
	mu sync.RWMutex
}

func OpenCatalog(dir string) (*Catalog, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "catalog.db")
	db, err := sql.Open(driverName, "file:"+fileURI(path)+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`create table if not exists tenants(
		name text primary key,
		key_sha256 text not null unique,
		note text not null default '',
		max_active integer not null default 20000,
		max_bytes integer not null default 20000000,
		created_at integer not null)`)

	return &Catalog{db: db}, err
}

func HashKey(key string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(key)))
	return hex.EncodeToString(sum[:])
}

func (c *Catalog) Lookup(key string) (Tenant, error) {
	var t Tenant
	h := HashKey(key)
	row := c.db.QueryRow(`select name, key_sha256, note, max_active, max_bytes from tenants where key_sha256=?`, h)
	err := row.Scan(&t.Name, &t.KeySHA, &t.Note, &t.Quota.MaxActive, &t.Quota.MaxBytes)
	if errors.Is(err, sql.ErrNoRows) {
		// constant-time compare against every stored hash as a timing guard
		rows, _ := c.db.Query(`select key_sha256 from tenants`)
		if rows != nil {
			defer rows.Close()
			for rows.Next() {
				var stored string
				rows.Scan(&stored)
				subtle.ConstantTimeCompare([]byte(stored), []byte(h))
			}
		}
		return Tenant{}, errNotFound
	}
	return t, err
}

func (c *Catalog) Add(name, key, note string) error {
	_, err := c.db.Exec(`insert into tenants(name, key_sha256, note, created_at) values(?,?,?,?)
		on conflict(name) do update set key_sha256=excluded.key_sha256, note=excluded.note`,
		name, HashKey(key), note, time.Now().Unix())
	return err
}

func (c *Catalog) List() ([]Tenant, error) {
	rows, err := c.db.Query(`select name, note, max_active, max_bytes, created_at from tenants order by name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Tenant
	for rows.Next() {
		var t Tenant
		var created int64
		rows.Scan(&t.Name, &t.Note, &t.Quota.MaxActive, &t.Quota.MaxBytes, &created)
		out = append(out, t)
	}
	return out, rows.Err()
}

type counters struct {
	reads, writes, searches, hits atomic.Int64
}

type Server struct {
	catalog  *Catalog
	dir      string
	markdown bool
	idle     time.Duration
	started  time.Time
	mu       sync.Mutex
	stores   map[string]*Store
	counts   map[string]*counters
	everOpen map[string]bool
	idleKill atomic.Int64
	reopens  atomic.Int64
}

func NewServer(dir string, mirror bool) (*Server, error) {
	cat, err := OpenCatalog(dir)
	if err != nil {
		return nil, err
	}
	return &Server{
		catalog:  cat,
		dir:      dir,
		markdown: mirror,
		idle:     30 * time.Minute,
		started:  time.Now(),
		stores:   map[string]*Store{},
		counts:   map[string]*counters{},
		everOpen: map[string]bool{},
	}, nil
}

// migrateAll opens every registered tenant once, which runs the additive
// schema/index migration and rebuilds the tag relation, then exits. It is safe
// to run repeatedly and is meant to be called while the service is stopped.
func (s *Server) migrateAll() error {
	tenants, err := s.catalog.List()
	if err != nil {
		return err
	}
	for _, t := range tenants {
		st, err := OpenTenant(s.dir, t.Name, false)
		if err != nil {
			return fmt.Errorf("%s: %w", t.Name, err)
		}
		res, err := st.Maint("tags")
		closeErr := st.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", t.Name, err)
		}
		if closeErr != nil {
			return fmt.Errorf("%s: %w", t.Name, closeErr)
		}
		fmt.Printf("%s: active_with_tags=%v tag_rows=%v\n",
			t.Name, res["active_with_tags"], res["tag_rows"])
	}
	return nil
}

// store opens a tenant database on first use. Idle tenants are closed again by
// sweepIdle, so an unused friend costs neither a file handle nor page cache.
func (s *Server) store(name string) (*Store, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.stores[name]; ok {
		st.markUsed()
		return st, nil
	}
	st, err := OpenTenant(s.dir, name, s.markdown)
	if err != nil {
		return nil, err
	}
	if s.everOpen[name] {
		s.reopens.Add(1)
	}
	s.everOpen[name] = true
	s.stores[name] = st
	if _, ok := s.counts[name]; !ok {
		s.counts[name] = &counters{}
	}
	return st, nil
}

func (s *Server) bump(name string, kind string, n int64) {
	s.mu.Lock()
	c, ok := s.counts[name]
	if !ok {
		c = &counters{}
		s.counts[name] = c
	}
	s.mu.Unlock()
	switch kind {
	case "read":
		c.reads.Add(n)
	case "write":
		c.writes.Add(n)
	case "search":
		c.searches.Add(n)
	case "hit":
		c.hits.Add(n)
	}
}

// sweepIdle closes tenant databases that have not been touched recently and
// flushes their counters first, so the process RSS tracks active users.
func (s *Server) sweepIdle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, st := range s.stores {
		if st.Idle() < s.idle {
			continue
		}
		if c, ok := s.counts[name]; ok {
			st.StatsSnapshot(c.reads.Swap(0), c.writes.Swap(0), c.searches.Swap(0), c.hits.Swap(0))
		}
		st.Close()
		delete(s.stores, name)
		s.idleKill.Add(1)
		log.Printf("closed idle tenant %s", name)
	}
}

func (s *Server) flushCounters() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, st := range s.stores {
		c, ok := s.counts[name]
		if !ok {
			continue
		}
		st.StatsSnapshot(c.reads.Swap(0), c.writes.Swap(0), c.searches.Swap(0), c.hits.Swap(0))
	}
}

func (s *Server) countersFor(name string) *counters {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.counts[name]
	if !ok {
		c = &counters{}
		s.counts[name] = c
	}
	return c
}

func (s *Server) tenantNamed(r *http.Request) (*Store, Tenant, error) {
	auth := r.Header.Get("Authorization")
	key := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	if key == auth || key == "" {
		key = strings.TrimSpace(r.Header.Get("X-Api-Key"))
	}
	if key == "" {
		return nil, Tenant{}, fmt.Errorf("missing api key")
	}
	t, err := s.catalog.Lookup(key)
	if err != nil {
		return nil, Tenant{}, fmt.Errorf("invalid api key")
	}
	st, err := s.store(t.Name)
	return st, t, err
}

// tenant resolves the caller. Direct clients present their own key, which maps
// to a shard through the catalog. The gateway terminates client auth and
// forwards the caller's name in X-Memvault-Tenant; that path is trusted only
// from loopback, which is the only interface the service listens on.
func (s *Server) tenant(r *http.Request) (*Store, Tenant, error) {
	if name := strings.TrimSpace(r.Header.Get("X-Memvault-Tenant")); name != "" {
		if !isLoopback(r.RemoteAddr) {
			return nil, Tenant{}, fmt.Errorf("X-Memvault-Tenant is accepted from loopback only")
		}
		if !validTenantName(name) {
			return nil, Tenant{}, fmt.Errorf("invalid tenant name %q", name)
		}
		st, err := s.store(name)
		if err != nil {
			return nil, Tenant{}, err
		}
		return st, Tenant{Name: name}, nil
	}
	return s.tenantNamed(r)
}

// validTenantName keeps a header value from escaping the tenants directory or
// turning into a surprising filename.
func validTenantName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// statusRecorder keeps the response code for the HTTP metrics. Unwrap lets
// http.ResponseController reach the real writer, so the MCP stream keeps its
// flush and deadline behaviour through this wrapper.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (w *statusRecorder) WriteHeader(code int) {
	if w.status != 0 {
		return
	}
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusRecorder) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = 200
	}
	return w.ResponseWriter.Write(p)
}

func (w *statusRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusRecorder) Flush() {
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func statusClass(code int) string {
	switch {
	case code >= 500:
		return "5xx"
	case code >= 400:
		return "4xx"
	case code >= 300:
		return "3xx"
	case code >= 200:
		return "2xx"
	default:
		return "1xx"
	}
}

func metricsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w}
		metrics.httpInFlight.Add(1)
		start := time.Now()
		defer func() {
			metrics.httpInFlight.Add(-1)
			route := r.Pattern
			if route == "" {
				route = "unmatched"
			}
			code := rec.status
			if code == 0 {
				code = 200
			}
			metrics.observeHTTP(r.Method, route, statusClass(code), time.Since(start))
		}()
		next.ServeHTTP(rec, r)
	})
}

// handleMetrics is the process-wide Prometheus surface. It carries no tenant
// label by default: per-tenant series are high cardinality and the service
// already isolates tenants physically. It is loopback-only, like the other
// administrative endpoints.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if !isLoopback(r.RemoteAddr) {
		writeErr(w, 403, "metrics endpoint is loopback only")
		return
	}
	var b strings.Builder
	metrics.render(&b)

	s.mu.Lock()
	tenants := len(s.stores)
	var read, write sql.DBStats
	for _, st := range s.stores {
		rs := st.rdb.Stats()
		read.WaitCount += rs.WaitCount
		read.WaitDuration += rs.WaitDuration
		read.OpenConnections += rs.OpenConnections
		read.InUse += rs.InUse
		read.Idle += rs.Idle
		read.MaxOpenConnections += rs.MaxOpenConnections
		ws := st.db.Stats()
		write.WaitCount += ws.WaitCount
		write.WaitDuration += ws.WaitDuration
		write.OpenConnections += ws.OpenConnections
		write.InUse += ws.InUse
		write.Idle += ws.Idle
		write.MaxOpenConnections += ws.MaxOpenConnections
	}
	s.mu.Unlock()

	fmt.Fprintf(&b, "# HELP memvault_tenant_open Tenant databases currently open\n")
	fmt.Fprintf(&b, "# TYPE memvault_tenant_open gauge\nmemvault_tenant_open %d\n", tenants)
	fmt.Fprintf(&b, "# HELP memvault_tenant_idle_closed_total Tenant databases closed after the idle window\n")
	fmt.Fprintf(&b, "# TYPE memvault_tenant_idle_closed_total counter\nmemvault_tenant_idle_closed_total %d\n", s.idleKill.Load())
	fmt.Fprintf(&b, "# HELP memvault_tenant_reopen_total Tenant databases opened again after an idle close\n")
	fmt.Fprintf(&b, "# TYPE memvault_tenant_reopen_total counter\nmemvault_tenant_reopen_total %d\n", s.reopens.Load())
	fmt.Fprintf(&b, "# HELP memvault_db_open_connections Open SQLite connections by pool\n")
	fmt.Fprintf(&b, "# TYPE memvault_db_open_connections gauge\n")
	fmt.Fprintf(&b, "memvault_db_open_connections{pool=\"read\"} %d\n", read.OpenConnections)
	fmt.Fprintf(&b, "memvault_db_open_connections{pool=\"write\"} %d\n", write.OpenConnections)
	fmt.Fprintf(&b, "# HELP memvault_db_in_use_connections SQLite connections currently in use\n")
	fmt.Fprintf(&b, "# TYPE memvault_db_in_use_connections gauge\n")
	fmt.Fprintf(&b, "memvault_db_in_use_connections{pool=\"read\"} %d\n", read.InUse)
	fmt.Fprintf(&b, "memvault_db_in_use_connections{pool=\"write\"} %d\n", write.InUse)
	fmt.Fprintf(&b, "# HELP memvault_db_wait_seconds_total Time spent waiting for a SQLite connection\n")
	fmt.Fprintf(&b, "# TYPE memvault_db_wait_seconds_total counter\n")
	fmt.Fprintf(&b, "memvault_db_wait_seconds_total{pool=\"read\"} %g\n", read.WaitDuration.Seconds())
	fmt.Fprintf(&b, "memvault_db_wait_seconds_total{pool=\"write\"} %g\n", write.WaitDuration.Seconds())
	fmt.Fprintf(&b, "# HELP memvault_db_wait_count_total Connection waits by pool\n")
	fmt.Fprintf(&b, "# TYPE memvault_db_wait_count_total counter\n")
	fmt.Fprintf(&b, "memvault_db_wait_count_total{pool=\"read\"} %d\n", read.WaitCount)
	fmt.Fprintf(&b, "memvault_db_wait_count_total{pool=\"write\"} %d\n", write.WaitCount)

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	fmt.Fprintf(&b, "# HELP memvault_process_heap_bytes Go heap currently allocated\n")
	fmt.Fprintf(&b, "# TYPE memvault_process_heap_bytes gauge\nmemvault_process_heap_bytes %d\n", ms.HeapAlloc)
	fmt.Fprintf(&b, "# HELP memvault_process_sys_bytes Go runtime memory obtained from the OS\n")
	fmt.Fprintf(&b, "# TYPE memvault_process_sys_bytes gauge\nmemvault_process_sys_bytes %d\n", ms.Sys)
	fmt.Fprintf(&b, "# HELP memvault_process_goroutines Goroutines currently running\n")
	fmt.Fprintf(&b, "# TYPE memvault_process_goroutines gauge\nmemvault_process_goroutines %d\n", runtime.NumGoroutine())
	fmt.Fprintf(&b, "# HELP memvault_process_start_time_seconds Unix time the process started\n")
	fmt.Fprintf(&b, "# TYPE memvault_process_start_time_seconds gauge\nmemvault_process_start_time_seconds %d\n", s.started.Unix())
	fmt.Fprintf(&b, "# HELP memvault_build_info Build identity\n")
	fmt.Fprintf(&b, "# TYPE memvault_build_info gauge\nmemvault_build_info{version=%q,backend=%q} 1\n", version, backend)

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	io.WriteString(w, b.String())
}

func main() {
	var (
		addr     = flag.String("addr", "127.0.0.1:8342", "listen address")
		dir      = flag.String("dir", "/var/lib/memvault", "data directory")
		addKey   = flag.String("add-tenant", "", "register tenant as name:apikey[:note]")
		list     = flag.Bool("list-tenants", false, "list tenants")
		bench    = flag.Bool("bench", false, "run built-in benchmark")
		migrate  = flag.Bool("migrate", false, "open every tenant, add new indexes, rebuild tag relations, then exit")
		mdMirror = flag.Bool("markdown", false, "mirror memories into markdown sidecars")
		cacheMB  = flag.Int("cache-mb", 16, "page cache per connection, in MiB")
		mmapMB   = flag.Int("mmap-mb", 64, "memory-mapped read window, in MiB; 0 disables")
		candMul  = flag.Int("candidates", 6, "FTS candidates fetched per requested hit before rerank")
	)
	flag.Parse()

	cacheKiB = *cacheMB * 1024
	mmapMiB = *mmapMB
	candidatesMul = *candMul

	srv, err := NewServer(*dir, *mdMirror)
	if err != nil {
		log.Fatal(err)
	}

	switch {
	case *addKey != "":
		parts := strings.SplitN(*addKey, ":", 3)
		if len(parts) < 2 {
			log.Fatal("-add-tenant wants name:apikey[:note]")
		}
		note := ""
		if len(parts) == 3 {
			note = parts[2]
		}
		if err := srv.catalog.Add(parts[0], parts[1], note); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("tenant %q registered\n", parts[0])
		return
	case *list:
		ts, err := srv.catalog.List()
		if err != nil {
			log.Fatal(err)
		}
		for _, t := range ts {
			sha := t.KeySHA
			if len(sha) > 12 {
				sha = sha[:12]
			}
			fmt.Printf("%-20s %-40s %s\n", t.Name, t.Note, sha)
		}
		return
	case *migrate:
		if err := srv.migrateAll(); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *bench {
		if err := runBench(*dir, *mdMirror); err != nil {
			log.Fatal(err)
		}
		return
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true, "backend": backend, "time": time.Now().Unix()})
	})
	mux.HandleFunc("/v1/memory", srv.handleMemory)
	mux.HandleFunc("/v1/memory/", srv.handleMemory)
	mux.HandleFunc("/v1/search", srv.handleSearch)
	mux.HandleFunc("/v1/timeline", srv.handleTimeline)
	mux.HandleFunc("/v1/delta", srv.handleDelta)
	mux.HandleFunc("/v1/profile", srv.handleProfile)
	mux.HandleFunc("/v1/stats", srv.handleStats)
	mux.HandleFunc("/v1/maint", srv.handleMaint)
	mux.HandleFunc("/v1/daily", srv.handleDaily)
	mux.HandleFunc("/v1/admin/daily", srv.handleAdminDaily)
	mux.HandleFunc("/v1/export", srv.handleExport)
	mux.HandleFunc("/v1/merge", srv.handleMerge)
	mux.HandleFunc("/v1/archive", srv.handleArchive)
	mux.HandleFunc("/v1/metrics", srv.handleMetrics)
	mux.Handle("/mcp", srv.handleMCP())

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("panic: %v", rec)
				writeErr(w, 500, "internal error")
			}
		}()
		mux.ServeHTTP(w, r)
	})

	server := &http.Server{
		Addr:              *addr,
		Handler:           metricsMiddleware(handler),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	go func() {
		t := time.NewTicker(5 * time.Minute)
		defer t.Stop()
		for range t.C {
			srv.sweepIdle()
		}
	}()
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for range t.C {
			srv.flushCounters()
		}
	}()

	log.Printf("memvault listening on %s (backend=%s, dir=%s, idle=%s)", *addr, backend, *dir, srv.idle)
	log.Fatal(server.ListenAndServe())
}

func (s *Server) handleMemory(w http.ResponseWriter, r *http.Request) {
	st, t, err := s.tenant(r)
	if err != nil {
		writeErr(w, 401, err.Error())
		return
	}
	if r.Method == http.MethodPost || r.Method == http.MethodPatch || r.Method == http.MethodPut || r.Method == http.MethodDelete {
		s.bump(t.Name, "write", 1)
	} else {
		s.bump(t.Name, "read", 1)
	}
	switch r.Method {
	case http.MethodPost:
		var req struct {
			SaveReq
			Supersedes []json.RawMessage `json:"supersedes"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeErr(w, 400, "bad json: "+err.Error())
			return
		}
		m, dup, err := st.Save(req.SaveReq)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		out := map[string]any{"id": m.ID, "duplicate": dup, "tier": m.Tier, "kind": m.Kind, "created_at": m.CreatedAt}
		if ids := rawIDs(req.Supersedes); len(ids) > 0 {
			if n, err := st.Supersede(ids, m.ID); err == nil && n > 0 {
				out["superseded"] = n
			}
		}
		writeJSON(w, 200, out)
	case http.MethodGet:
		id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/v1/memory/"), 10, 64)
		if err != nil {
			writeErr(w, 400, "bad id")
			return
		}
		m, err := st.Get(id)
		if errors.Is(err, errNotFound) {
			writeErr(w, 404, "not found")
			return
		}
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, m)
	case http.MethodPatch, http.MethodPut:
		var req UpdateReq
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeErr(w, 400, "bad json: "+err.Error())
			return
		}
		m, err := st.Update(req)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		writeJSON(w, 200, m)
	case http.MethodDelete:
		var req struct {
			IDs  []int64 `json:"ids"`
			Hard bool    `json:"hard"`
		}
		json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
		n, err := st.Forget(req.IDs, req.Hard)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"forgotten": n})
	default:
		writeErr(w, 405, "method not allowed")
	}
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	st, t, err := s.tenant(r)
	if err != nil {
		writeErr(w, 401, err.Error())
		return
	}
	s.bump(t.Name, "search", 1)
	var req SearchReq
	req.Query = r.URL.Query().Get("q")
	if req.Query == "" && r.Method == http.MethodPost {
		var body struct {
			Q      string   `json:"q"`
			Kinds  []string `json:"kinds"`
			Tiers  []string `json:"tiers"`
			Tags   []string `json:"tags"`
			Since  string   `json:"since"`
			Until  string   `json:"until"`
			Axis   string   `json:"axis"`
			Limit  int      `json:"limit"`
			Offset int      `json:"offset"`
			Status string   `json:"status"`
		}
		json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body)
		req.Query, req.Kinds, req.Tiers, req.Tags = body.Q, body.Kinds, body.Tiers, body.Tags
		req.Axis, req.Limit, req.Offset, req.Status = body.Axis, body.Limit, body.Offset, body.Status
		req.Since = parseTimeOr(body.Since, 0)
		req.Until = parseTimeOr(body.Until, 0)
	} else {
		req.Kinds = splitCSV(r.URL.Query().Get("kind"))
		req.Tiers = splitCSV(r.URL.Query().Get("tier"))
		// Repeated ?tag= values intersect, matching the POST form.
		for _, v := range r.URL.Query()["tag"] {
			req.Tags = append(req.Tags, splitCSV(v)...)
		}
		req.Axis = r.URL.Query().Get("axis")
		req.Status = r.URL.Query().Get("status")
		req.Since = parseTimeOr(r.URL.Query().Get("since"), 0)
		req.Until = parseTimeOr(r.URL.Query().Get("until"), 0)
		if v := r.URL.Query().Get("limit"); v != "" {
			req.Limit, _ = strconv.Atoi(v)
		}
		if v := r.URL.Query().Get("offset"); v != "" {
			req.Offset, _ = strconv.Atoi(v)
		}
	}
	res, err := st.Search(req)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.bump(t.Name, "hit", int64(len(res.Hits)))
	writeJSON(w, 200, res)
}

func (s *Server) handleTimeline(w http.ResponseWriter, r *http.Request) {
	st, _, err := s.tenant(r)
	if err != nil {
		writeErr(w, 401, err.Error())
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	entries, err := st.Timeline(parseTimeOr(q.Get("from"), 0), parseTimeOr(q.Get("to"), 0),
		q.Get("axis"), splitCSV(q.Get("kind")), limit)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"count": len(entries), "entries": entries})
}

func (s *Server) handleDelta(w http.ResponseWriter, r *http.Request) {
	st, _, err := s.tenant(r)
	if err != nil {
		writeErr(w, 401, err.Error())
		return
	}
	q := r.URL.Query()
	res, err := st.Delta(parseTimeOr(defaultStr(q.Get("since"), "-7d"), 0), parseTimeOr(q.Get("until"), 0), q.Get("bucket"))
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, res)
}

func (s *Server) handleProfile(w http.ResponseWriter, r *http.Request) {
	st, _, err := s.tenant(r)
	if err != nil {
		writeErr(w, 401, err.Error())
		return
	}
	q := r.URL.Query()
	core, _ := strconv.Atoi(q.Get("prefs"))
	facts, _ := strconv.Atoi(q.Get("facts"))
	out, err := st.Profile(core, facts)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, out)
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	st, _, err := s.tenant(r)
	if err != nil {
		writeErr(w, 401, err.Error())
		return
	}
	out, err := st.Stats()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, out)
}

func (s *Server) handleMerge(w http.ResponseWriter, r *http.Request) {
	st, t, err := s.tenant(r)
	if err != nil {
		writeErr(w, 401, err.Error())
		return
	}
	var req MergeReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, 400, "bad json: "+err.Error())
		return
	}
	m, err := st.Merge(req)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	s.bump(t.Name, "write", 1)
	writeJSON(w, 200, map[string]any{"id": m.ID, "merged": len(req.IDs), "kind": m.Kind, "tier": m.Tier})
}

func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	st, _, err := s.tenant(r)
	if err != nil {
		writeErr(w, 401, err.Error())
		return
	}
	since := parseTimeOr(r.URL.Query().Get("since"), now()-30*86400)
	out := r.URL.Query().Get("out")
	if out == "" {
		out = filepath.Join(s.dir, "cold", "manual")
	}
	path, err := st.ExportCold(out, since)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	fi, _ := os.Stat(path)
	size := int64(0)
	if fi != nil {
		size = fi.Size()
	}
	writeJSON(w, 200, map[string]any{"path": path, "bytes": size, "since": since})
}

// handleArchive moves memories to the compressed cold table. Rows leave the
// hot database, so the space is reused by later writes.
func (s *Server) handleArchive(w http.ResponseWriter, r *http.Request) {
	st, _, err := s.tenant(r)
	if err != nil {
		writeErr(w, 401, err.Error())
		return
	}
	var req struct {
		IDs    []int64 `json:"ids"`
		Reason string  `json:"reason"`
		Before string  `json:"before"`
		Limit  int     `json:"limit"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
	ids := req.IDs
	if len(ids) == 0 {
		limit := req.Limit
		if limit <= 0 || limit > 5000 {
			limit = 1000
		}
		before := parseTimeOr(req.Before, 0)
		q := `select id from memories where status<>'active' or (expires_at>0 and expires_at<=?)`
		args := []any{now()}
		if before > 0 {
			q += ` and created_at < ?`
			args = append(args, before)
		}
		q += ` order by created_at limit ?`
		args = append(args, limit)
		rows, err := st.rdb.Query(q, args...)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		for rows.Next() {
			var id int64
			rows.Scan(&id)
			ids = append(ids, id)
		}
		rows.Close()
	}
	if len(ids) == 0 {
		writeJSON(w, 200, map[string]any{"archived": 0, "candidates": 0})
		return
	}
	n, err := st.Archive(ids, defaultStr(req.Reason, "manual"))
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"archived": n, "candidates": len(ids)})
}

func (s *Server) handleDaily(w http.ResponseWriter, r *http.Request) {
	st, t, err := s.tenant(r)
	if err != nil {
		writeErr(w, 401, err.Error())
		return
	}
	s.mu.Lock()
	if c, ok := s.counts[t.Name]; ok && st != nil {
		st.StatsSnapshot(c.reads.Swap(0), c.writes.Swap(0), c.searches.Swap(0), c.hits.Swap(0))
	}
	s.mu.Unlock()
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	rows, err := st.DailyStats(days)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"tenant": t.Name, "days": rows})
}

// handleAdminDaily aggregates the retained per-day counters across tenants for
// the nightly report. It is bound to loopback only by the caller's firewall.
func (s *Server) handleAdminDaily(w http.ResponseWriter, r *http.Request) {
	if !isLoopback(r.RemoteAddr) {
		writeErr(w, 403, "admin endpoint is loopback only")
		return
	}
	s.flushCounters()
	st, err := OpenCatalog(s.dir)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer st.db.Close()
	tenants, err := st.List()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	type row struct {
		Tenant string `json:"tenant"`
		Day    string `json:"day"`
		Reads  int64  `json:"reads"`
		Writes int64  `json:"writes"`
		Search int64  `json:"searches"`
		Hits   int64  `json:"hits"`
	}
	var out []row
	for _, t := range tenants {
		ts, err := OpenTenant(s.dir, t.Name, false)
		if err != nil {
			continue
		}
		days, err := ts.DailyStats(2)
		ts.Close()
		if err != nil {
			continue
		}
		for _, d := range days {
			out = append(out, row{
				Tenant: t.Name,
				Day:    d["day"].(string),
				Reads:  d["reads"].(int64),
				Writes: d["writes"].(int64),
				Search: d["searches"].(int64),
				Hits:   d["hits"].(int64),
			})
		}
	}
	writeJSON(w, 200, map[string]any{"rows": out, "generated_at": time.Now().Unix()})
}

func (s *Server) handleMaint(w http.ResponseWriter, r *http.Request) {
	st, _, err := s.tenant(r)
	if err != nil {
		writeErr(w, 401, err.Error())
		return
	}
	op := r.URL.Query().Get("op")
	if op == "" {
		op = "expire"
	}
	out, err := st.Maint(op)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, out)
}

// handleMCP speaks a minimal line-delimited JSON-RPC subset so the service can
// be attached as an MCP server without an SDK dependency.
// mcpInstructions is returned from initialize. MCP clients surface this text to
// the model, which is what removes the friction of an otherwise bare toolset.
const mcpInstructions = `memvault 是跨会话长期记忆。它只存精炼结论，不存原文。只有三个工具：mem_save 写入，mem_recall 读取，mem_forget 删除。运维动作（统计、归档、压缩、导出）走 HTTP，不在工具面上。

开始会话时：
1. 调用 mem_recall 并传 scope="profile"，取常驻画像（偏好、关键事实、未完成事项），一次即可，别重复取。
2. 只有当用户提到过去、上次、之前，或需要延续某个决定时，才再用 mem_recall 检索。

查询：
- 2-4 个关键词，中英文都可以，中文两字词也能命中。
- 标签是前置过滤：确定要看的类别时给 tags，只在带这些标签的条目里找；多个标签取交集。
- 标签命中排在正文命中之前，返回里的 via 字段说明这条是靠 tag 还是 text 命中。
- 检索结果是摘要（约 140 字），确实需要原文时用 ids 取全文，一次 1-3 条。
- 时间范围用 since/until（支持 2026-12-01、-7d、-30d），axis 选 occurred（事情何时发生）或 created（何时记下）。
- 问「最近有什么变化」时给 since 加 bucket=week，直接拿汇总，不要自己遍历时间线。
- 默认一页 6 条，最多 20 条。看 total / has_more 判断是否有下一页；提示里说在翻页时，改用标签或缩小时间窗，比继续 offset 更省上下文。

写入：
- 一条记忆只写一个结论，控制在一两句话。pref ≤400 字、event ≤600 字、fact/task ≤800 字、proc ≤1200 字，超了会被拒。
- 不要存日志、diff、整段对话、文件内容。这些留在代码库或文档里。
- tags 是检索钩子：3-6 个短词，包含同义词、别名、你将来会用来搜的词。检索时标签的权重高于正文，写对标签比把词塞进正文更有效。
- 同一主题会被更新的值，用 subject + slot（如 svc.example.port），新值会自动把旧值标为 superseded。
- 用户偏好用 kind=pref，事实用 fact，发生的事用 event 并给 occurred_at，未完成的事用 task。
- 合并多条旧结论时，新写一条并把旧 id 放进 supersedes，旧条目会保留为 superseded 而不是被删掉。
- 写入只回一个 id，不要复述正文。

治理：
- 同一件事反复出现、措辞不同时，用 supersedes 合并成一句更短的话。
- 判断已经过期或不再成立，用 mem_forget；默认软删除，保留可追溯性；hard=true 才物理删除。
- 不要为了「保持整洁」批量清理，只在确实发现重复或错误时处理。

回答用户时不要提到记忆工具、id、score 这些内部细节，直接用记忆里的内容。`

// tagDigestInstructions appends this tenant's tag vocabulary to initialize, so
// a first connection can surface the categories earlier sessions used before
// the model has issued a single recall.
func tagDigestInstructions(d TagSummary) string {
	if len(d.Tags) == 0 {
		return ""
	}
	parts := make([]string, 0, len(d.Tags))
	for _, t := range d.Tags {
		parts = append(parts, fmt.Sprintf("%s×%d", t.Tag, t.Count))
	}
	return "\n\n标签回顾：该用户之前的会话留下过这些标签（按当前有效记忆的条数）：" +
		strings.Join(parts, "、") +
		"。首次回复时可以顺带提一句，方便用户确认分类习惯；需要按标签回忆时，调用 mem_recall 并传 scope=\"tags\"。"
}

type mcpTenantKey struct{}

type mcpTenantBinding struct {
	store  *Store
	tenant Tenant
}

// handleMCP serves the Streamable HTTP transport through the official MCP SDK.
// The SDK owns GET/SSE, protocol validation and response framing; tenant
// resolution runs before it so every request is bound to one store. Stateless
// + JSON keeps direct HTTP clients and the gateway's fan-out simple: memvault
// has no server-initiated messages, so there is no session stream to keep open.
func (s *Server) handleMCP() http.Handler {
	sdk := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		b, ok := r.Context().Value(mcpTenantKey{}).(mcpTenantBinding)
		if !ok {
			return nil
		}
		return s.newMCPUniverse(b.store)
	}, &mcp.StreamableHTTPOptions{
		Stateless:           true,
		JSONResponse:        true,
		MaxRequestBodyBytes: 2 << 20,
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st, t, err := s.tenant(r)
		if err != nil {
			writeErr(w, 401, err.Error())
			return
		}
		// The SDK may keep a GET stream open; the server-wide 60s write
		// deadline is meant for the short JSON endpoints.
		if rc := http.NewResponseController(w); rc != nil {
			_ = rc.SetWriteDeadline(time.Time{})
		}
		ctx := context.WithValue(r.Context(), mcpTenantKey{}, mcpTenantBinding{store: st, tenant: t})
		sdk.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) newMCPUniverse(st *Store) *mcp.Server {
	instructions := mcpInstructions
	if digest, err := st.TagDigest(12); err == nil {
		instructions += tagDigestInstructions(digest)
	}
	ms := mcp.NewServer(&mcp.Implementation{Name: "memvault", Version: version}, &mcp.ServerOptions{
		Instructions: instructions,
	})
	for _, def := range toolDefs() {
		name, _ := def["name"].(string)
		desc, _ := def["description"].(string)
		ms.AddTool(&mcp.Tool{
			Name:        name,
			Description: desc,
			InputSchema: def["inputSchema"],
			Annotations: toolAnnotations(name),
		}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			start := time.Now()
			var args json.RawMessage
			if req.Params != nil {
				args = req.Params.Arguments
			}
			out, err := s.callTool(st, name, args)
			outcome := "ok"
			if err != nil {
				outcome = "error"
			}
			metrics.observeOp("mcp_tool", name, outcome, time.Since(start))
			if err != nil {
				return &mcp.CallToolResult{
					IsError: true,
					Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
				}, nil
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: out}}}, nil
		})
	}
	return ms
}

// toolAnnotations let MCP clients reason about safety without parsing the
// description. Destroying memory is the one destructive operation; recall is
// read-only, and a repeated save collapses into the same row.
func toolAnnotations(name string) *mcp.ToolAnnotations {
	open := false
	ann := &mcp.ToolAnnotations{OpenWorldHint: &open}
	switch name {
	case "mem_recall":
		ann.ReadOnlyHint = true
	case "mem_forget":
		destructive := true
		ann.DestructiveHint = &destructive
	case "mem_save":
		ann.IdempotentHint = true
	}
	return ann
}

func toolDefs() []map[string]any {
	str := map[string]any{"type": "string"}
	num := map[string]any{"type": "integer"}
	arrStr := map[string]any{"type": "array", "items": str}
	return []map[string]any{
		{"name": "mem_save",
			"description": "存一条精炼记忆，跨会话长期保留。只写结论：不贴日志、diff、文件内容或整段对话。正文上限：偏好 400、事件 600、事实/待办 800、步骤 1200 字，超限会被拒。正文完全相同的自动合并。tags 是检索钩子，写 3-6 个短词（同义词、别名、你将来会搜的词）；检索时标签命中的权重高于正文命中，写对标签比把词塞进正文更有效。同一主题会被后续更新时用 subject+slot（如 svc.example.port），新值自动取代旧值；要合并多条旧记忆，把它们的 id 放进 supersedes。",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
				"body": str,
				"kind": map[string]any{"type": "string", "enum": []string{"pref", "fact", "event", "task", "proc"},
					"description": "pref 偏好 / fact 事实 / event 事件（配 occurred_at）/ task 待办 / proc 步骤，默认 fact"},
				"tags":    map[string]any{"type": "array", "items": str, "description": "3-6 个检索钩子短词"},
				"title":   str,
				"subject": str, "slot": str,
				"importance":  num,
				"occurred_at": map[string]any{"type": "string", "description": "事情发生时间，如 2026-12-08 或 -3d"},
				"supersedes":  map[string]any{"type": "array", "items": str, "description": "被本条取代的旧记忆 id"},
			}, "required": []string{"body"}}},
		{"name": "mem_recall",
			"description": "读取记忆，三种用法合一：给 q 做关键词检索（2-4 个词，中英文均可，中文两字也能命中）；给 ids 取全文；给 since+until 按时间看条目。tags 是前置过滤，写了就只在带这些标签的条目里找；标签命中排在正文命中之前。默认返回紧凑记录（id、类型、标题、标签、140 字摘要、分数、via 命中来源），需要全文时用 ids 再取一次，一次取 1-3 条。会话开始时用 scope=profile 取常驻画像（偏好、关键事实、待办，约 300-500 token），一次即可；不确定该搜什么时用 scope=tags 看该用户之前用过的标签及条数。按 tags 过滤时，返回里的 tag_counts 给出每个标签当前的有效条数，不受其他过滤与分页影响。",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
				"q":   str,
				"ids": map[string]any{"type": "array", "items": str, "description": "取全文的记忆 id"},
				"scope": map[string]any{"type": "string", "enum": []string{"profile", "tags"},
					"description": "profile = 会话开头的常驻画像；tags = 该用户之前用过的标签清单（按条数排序，默认 20 个，最多 100）"},
				"kinds": arrStr,
				"tags": map[string]any{"type": "array", "items": str,
					"description": "前置过滤：只在带这些标签的条目里检索，多个标签取交集。拿不准标签时先不写，用 q 搜。"},
				"since":  map[string]any{"type": "string", "description": "如 2026-12-01、-7d、-2w"},
				"until":  str,
				"axis":   map[string]any{"type": "string", "enum": []string{"created", "occurred"}, "description": "按记下时间还是按发生时间，默认 created"},
				"offset": map[string]any{"type": "integer", "description": "翻页偏移；返回里的 total / has_more 告诉你还有多少"},
				"limit":  map[string]any{"type": "integer", "description": "本页条数，默认 6，上限 20；scope=tags 时是标签数，默认 20，上限 100；整页还有约 3.5KB 的硬预算，超了会少给几条并标 truncated"},
				"bucket": map[string]any{"type": "string", "enum": []string{"day", "week", "hour"},
					"description": "给 since 时可选：返回该时间窗的变化汇总（新增数与治理动作），不给则列条目"},
			}}},
		{"name": "mem_forget",
			"description": "删除记忆。默认软删，保留可追溯；hard=true 物理删除。只在确认内容错误或已作废时用，不要为整洁批量清理。",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
				"ids":  arrStr,
				"hard": map[string]any{"type": "boolean"},
			}, "required": []string{"ids"}}},
	}
}

func (s *Server) callTool(st *Store, name string, raw json.RawMessage) (string, error) {
	switch name {
	case "mem_save":
		var req struct {
			SaveReq
			Supersedes []json.RawMessage `json:"supersedes"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			return "", err
		}
		m, dup, err := st.Save(req.SaveReq)
		if err != nil {
			return "", err
		}
		replaced, _ := st.Supersede(rawIDs(req.Supersedes), m.ID)
		out := map[string]any{"id": m.ID, "duplicate": dup, "kind": m.Kind, "tier": m.Tier}
		if replaced > 0 {
			out["superseded"] = replaced
		}
		return jsonStr(out)

	case "mem_recall":
		var body struct {
			Q      string   `json:"q"`
			IDs    []string `json:"ids"`
			Scope  string   `json:"scope"`
			Kinds  []string `json:"kinds"`
			Tags   []string `json:"tags"`
			Since  string   `json:"since"`
			Until  string   `json:"until"`
			Axis   string   `json:"axis"`
			Bucket string   `json:"bucket"`
			Limit  int      `json:"limit"`
			Offset int      `json:"offset"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			return "", err
		}
		switch {
		case body.Scope == "profile":
			out, err := st.Profile(0, 0)
			if err != nil {
				return "", err
			}
			return jsonStr(out)
		case body.Scope == "tags":
			out, err := st.TagDigest(body.Limit)
			if err != nil {
				return "", err
			}
			return jsonStr(out)
		case len(body.IDs) > 0:
			start := time.Now()
			out := []Mem{}
			for _, rawID := range body.IDs {
				id, err := strconv.ParseInt(rawID, 10, 64)
				if err != nil {
					continue
				}
				if m, err := st.Get(id); err == nil {
					out = append(out, m)
				}
			}
			metrics.observeOp("recall", "ids", "ok", time.Since(start))
			return jsonStr(out)
		case body.Bucket != "":
			res, err := st.Delta(parseTimeOr(orDefault(body.Since, "-7d"), 0), parseTimeOr(body.Until, 0), body.Bucket)
			if err != nil {
				return "", err
			}
			return jsonStr(res)
		case body.Q == "" && len(body.Tags) == 0:
			entries, err := st.Timeline(parseTimeOr(orDefault(body.Since, "-7d"), 0),
				parseTimeOr(body.Until, 0), body.Axis, body.Kinds, body.Limit)
			if err != nil {
				return "", err
			}
			return jsonStr(entries)
		default:
			res, err := st.Search(SearchReq{
				Query: body.Q, Kinds: body.Kinds, Tags: body.Tags, Axis: body.Axis,
				Limit: body.Limit, Offset: body.Offset,
				Since: parseTimeOr(body.Since, 0), Until: parseTimeOr(body.Until, 0),
			})
			if err != nil {
				return "", err
			}
			return jsonStr(res)
		}

	case "mem_forget":
		var body struct {
			IDs  []string `json:"ids"`
			Hard bool     `json:"hard"`
		}
		json.Unmarshal(raw, &body)
		var ids []int64
		for _, s := range body.IDs {
			if id, err := strconv.ParseInt(s, 10, 64); err == nil {
				ids = append(ids, id)
			}
		}
		n, err := st.Forget(ids, body.Hard)
		if err != nil {
			return "", err
		}
		return jsonStr(map[string]any{"forgotten": n})
	}
	return "", fmt.Errorf("unknown tool %q", name)
}

func jsonStr(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}

// isLoopback gates the cross-tenant report, which has no per-key identity.
func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// rawIDs accepts ids as JSON numbers or strings, because callers arrive with
// either depending on the transport.
func rawIDs(vals []json.RawMessage) []int64 {
	out := make([]int64, 0, len(vals))
	for _, raw := range vals {
		s := strings.Trim(string(raw), `"`)
		if id, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
			out = append(out, id)
		}
	}
	return out
}

func orDefault(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
