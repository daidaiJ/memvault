package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"
)

// Tunables, set from flags before any tenant is opened.
var (
	cacheKiB      = 8000 // per-connection page cache
	mmapMiB       = 64   // memory-mapped reads; 0 disables
	candidatesMul = 6    // FTS candidate multiple before rerank
)

const schema = `
pragma journal_mode=wal;
pragma synchronous=normal;
pragma busy_timeout=5000;
pragma foreign_keys=on;
pragma auto_vacuum=incremental;

create table if not exists memories(
  id integer primary key,
  kind text not null,
  tier text not null default 'long',
  subject text not null default '',
  slot text not null default '',
  title text not null default '',
  body text not null,
  tags text not null default '',
  tags_fts text not null default '',
  grams text not null default '',
  importance integer not null default 3,
  confidence integer not null default 3,
  status text not null default 'active',
  superseded_by integer not null default 0,
  valid_from integer not null,
  valid_to integer not null default 0,
  occurred_at integer not null default 0,
  created_at integer not null,
  updated_at integer not null,
  last_used_at integer not null default 0,
  use_count integer not null default 0,
  expires_at integer not null default 0,
  hash text not null,
  source text not null default '',
  payload text not null default '{}'
);

create index if not exists mem_time_created on memories(created_at desc);
create index if not exists mem_time_occurred on memories(occurred_at desc);
create index if not exists mem_kind on memories(kind, created_at desc);
create index if not exists mem_status on memories(status, created_at desc);
create index if not exists mem_slot on memories(subject, slot) where slot <> '';
create index if not exists mem_expiry on memories(expires_at) where expires_at > 0;
create unique index if not exists mem_hash on memories(hash) where status = 'active';
-- Profile reads three kinds from the active set in importance/reuse order.
-- Without this the planner walks mem_status and sorts every active row.
create index if not exists mem_profile
  on memories(kind, importance desc, last_used_at desc, created_at desc)
  where status = 'active';

-- Tag membership is a relation, not a substring of the tags column. The
-- padded-LIKE probe could not use an index and scanned every active row.
create table if not exists memory_tags(
  memory_id integer not null,
  tag text not null,
  primary key(memory_id, tag)
) without rowid;
create index if not exists memory_tags_tag on memory_tags(tag, memory_id);

create table if not exists meta(
  k text primary key,
  v text not null
);

create table if not exists archived(
  id integer primary key,
  kind text not null,
  tier text not null,
  subject text not null default '',
  slot text not null default '',
  title text not null default '',
  tags text not null default '',
  importance integer not null default 3,
  valid_from integer not null default 0,
  valid_to integer not null default 0,
  occurred_at integer not null default 0,
  created_at integer not null default 0,
  archived_at integer not null,
  reason text not null default '',
  orig_bytes integer not null default 0,
  blob blob not null
);

create index if not exists arc_time on archived(archived_at desc);

create table if not exists stats_daily(
  day text primary key,
  reads integer not null default 0,
  writes integer not null default 0,
  searches integer not null default 0,
  hits integer not null default 0,
  updated_at integer not null
);

create table if not exists events(
  id integer primary key,
  at integer not null,
  action text not null,
  memory_id integer not null default 0,
  detail text not null default ''
);

create index if not exists ev_time on events(at desc);

create virtual table if not exists mem_fts using fts5(
  title, body, tags, grams,
  content='memories', content_rowid='id',
  tokenize='unicode61 remove_diacritics 2'
);

create trigger if not exists mem_ai after insert on memories begin
  insert into mem_fts(rowid, title, body, tags, grams)
  values (new.id, new.title, new.body, new.tags_fts, new.grams);
end;

create trigger if not exists mem_ad after delete on memories begin
  insert into mem_fts(mem_fts, rowid, title, body, tags, grams)
  values ('delete', old.id, old.title, old.body, old.tags_fts, old.grams);
end;

create trigger if not exists mem_au after update of title, body, tags, tags_fts, grams on memories begin
  insert into mem_fts(mem_fts, rowid, title, body, tags, grams)
  values ('delete', old.id, old.title, old.body, old.tags_fts, old.grams);
  insert into mem_fts(rowid, title, body, tags, grams)
  values (new.id, new.title, new.body, new.tags_fts, new.grams);
end;
`

// Store is one tenant's database. Tenants never share a file.
// rdb is a multi-connection read pool; wdb is the single writer, because
// SQLite serialises writers anyway and a single handle keeps WAL contention
// predictable.
type Store struct {
	db       *sql.DB
	rdb      *sql.DB
	dir      string
	path     string
	markdown bool

	touchMu   sync.Mutex
	touchBuf  map[int64]int
	touchLast time.Time

	lastUsed atomic.Int64

	// dataVersion moves on every structural write. Cached aggregates keyed on
	// it stay exact within this process; touch flushes deliberately leave it
	// alone, so last_used_at in a cached digest can lag a few seconds.
	dataVersion atomic.Uint64

	digestMu    sync.Mutex
	digestValid bool
	digestVer   uint64
	digestVal   TagSummary
	digestWait  chan struct{}
}

// Idle reports how long the tenant has gone without a request.
func (s *Store) Idle() time.Duration {
	return time.Since(time.Unix(s.lastUsed.Load(), 0))
}

func (s *Store) markUsed() { s.lastUsed.Store(time.Now().Unix()) }

// touch records a hit in memory. Search stays read-only, so concurrent reads
// never contend for the single writer; the counters land in one UPDATE batch.
func (s *Store) touch(ids []int64) {
	s.touchMu.Lock()
	defer s.touchMu.Unlock()
	if s.touchBuf == nil {
		s.touchBuf = make(map[int64]int, 64)
	}
	for _, id := range ids {
		s.touchBuf[id]++
	}
	if len(s.touchBuf) >= 256 || time.Since(s.touchLast) > 10*time.Second {
		s.flushTouchLocked()
	}
}

func (s *Store) flushTouchLocked() {
	if len(s.touchBuf) == 0 {
		return
	}
	ts := now()
	var b strings.Builder
	b.WriteString("update memories set last_used_at=")
	b.WriteString(strconv.FormatInt(ts, 10))
	b.WriteString(", use_count=use_count+1 where id in (")
	first := true
	for id := range s.touchBuf {
		if !first {
			b.WriteByte(',')
		}
		first = false
		b.WriteString(strconv.FormatInt(id, 10))
	}
	b.WriteString(")")
	s.db.Exec(b.String())
	s.touchBuf = make(map[int64]int, 64)
	s.touchLast = time.Now()
}

func (s *Store) FlushTouch() {
	s.touchMu.Lock()
	defer s.touchMu.Unlock()
	s.flushTouchLocked()
}

type Mem struct {
	ID         int64    `json:"id"`
	Kind       string   `json:"k"`
	Tier       string   `json:"tier,omitempty"`
	Subject    string   `json:"sub,omitempty"`
	Slot       string   `json:"slot,omitempty"`
	Title      string   `json:"title,omitempty"`
	Body       string   `json:"body,omitempty"`
	Tags       []string `json:"tags,omitempty"`
	Importance int      `json:"imp,omitempty"`
	Confidence int      `json:"conf,omitempty"`
	Status     string   `json:"status,omitempty"`
	OccurredAt int64    `json:"occurred_at,omitempty"`
	CreatedAt  int64    `json:"created_at,omitempty"`
	UpdatedAt  int64    `json:"updated_at,omitempty"`
	ValidFrom  int64    `json:"valid_from,omitempty"`
	ValidTo    int64    `json:"valid_to,omitempty"`
	ExpiresAt  int64    `json:"expires_at,omitempty"`
	UseCount   int      `json:"use_count,omitempty"`
	LastUsed   int64    `json:"last_used_at,omitempty"`
	Source     string   `json:"source,omitempty"`
	Score      float64  `json:"score,omitempty"`
	Preview    string   `json:"preview,omitempty"`
	// Via says why the row came back, so the caller can tell a tag hit from a
	// body hit without re-reading the text.
	Via string `json:"via,omitempty"`
}

type SaveReq struct {
	Kind       string          `json:"kind"`
	Tier       string          `json:"tier"`
	Subject    string          `json:"subject"`
	Slot       string          `json:"slot"`
	Title      string          `json:"title"`
	Body       string          `json:"body"`
	Tags       []string        `json:"tags"`
	Importance int             `json:"importance"`
	Confidence int             `json:"confidence"`
	OccurredAt any             `json:"occurred_at"`
	ValidFrom  any             `json:"valid_from"`
	ExpiresAt  any             `json:"expires_at"`
	Source     string          `json:"source"`
	Payload    json.RawMessage `json:"payload"`
}

type SearchReq struct {
	Query  string
	Kinds  []string
	Tiers  []string
	Tags   []string
	Since  int64
	Until  int64
	Axis   string // created | occurred | valid
	Limit  int
	Offset int
	Status string
}

// SearchResult carries the page plus the numbers a caller needs to decide
// whether to ask for more, instead of silently truncating.
type SearchResult struct {
	Hits      []Hit `json:"hits"`
	Total     int   `json:"total"`
	Offset    int   `json:"offset"`
	HasMore   bool  `json:"has_more"`
	Truncated bool  `json:"truncated,omitempty"`
	// BudgetUsed is the estimated serialised size of the returned hits;
	// BudgetLimit is the hard page budget. They let a caller see how close the
	// page came to the cap without guessing from the text.
	BudgetUsed  int `json:"budget_used,omitempty"`
	BudgetLimit int `json:"budget_limit,omitempty"`
	// TagCounts reports each requested tag's current active population. Total
	// answers "how many rows match every filter"; this answers "how big is the
	// tag itself", which is what a caller needs before narrowing by it.
	TagCounts []TagCount `json:"tag_counts,omitempty"`
	// Hint is shown to the model. Flipping pages is the most common way an
	// agent burns its context window on this tool, so it is called out here.
	Hint string `json:"hint,omitempty"`
}

// TagCount is one requested tag filter and its active row count.
type TagCount struct {
	Tag   string `json:"tag"`
	Count int    `json:"count"`
}

var errNotFound = errors.New("memory not found")

func OpenTenant(dir, tenant string, mirror bool) (*Store, error) {
	root := filepath.Join(dir, "tenants")
	if err := os.MkdirAll(root, 0o750); err != nil {
		return nil, err
	}
	path := filepath.Join(root, tenant+".db")
	// WAL plus a higher wal_autocheckpoint: at the default 1000 pages a burst of
	// saves stalls on checkpoint fsyncs every few hundred rows. The pragma
	// syntax differs per driver, so each build tag supplies its own builder.
	dsn := "file:" + fileURI(path) + "?" + dsnPragmas(cacheKiB/1024, mmapMiB, false)
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	rdb, err := sql.Open(driverName, "file:"+fileURI(path)+"?"+dsnPragmas(cacheKiB/1024, mmapMiB, true))
	if err != nil {
		db.Close()
		return nil, err
	}
	rdb.SetMaxOpenConns(6)
	st := &Store{db: db, rdb: rdb, dir: dir, path: path, markdown: mirror}
	if err := st.ensureTagIndex(); err != nil {
		st.rdb.Close()
		st.db.Close()
		return nil, err
	}
	st.markUsed()
	return st, nil
}

// fileURI turns a filesystem path into a SQLite file: URI. Only characters that
// break URI parsing are escaped; path separators stay intact.
func fileURI(path string) string {
	p := filepath.ToSlash(path)
	return strings.NewReplacer("%", "%25", " ", "%20", "?", "%3F", "#", "%23").Replace(p)
}

func (s *Store) Close() error {
	s.FlushTouch()
	s.rdb.Close()
	return s.db.Close()
}

func (s *Store) bumpDataVersion() { s.dataVersion.Add(1) }

// insertTagsTx writes the tag relation for one memory. Tags arrive in the
// same underscore-normalised form cleanTags produces, so a filter can hit the
// (tag, memory_id) index directly. Superseded and soft-deleted rows keep their
// tags; status filtering happens on the join.
func insertTagsTx(tx *sql.Tx, id int64, tags []string) error {
	if len(tags) == 0 {
		return nil
	}
	var b strings.Builder
	args := make([]any, 0, len(tags)*2)
	b.WriteString(`insert or ignore into memory_tags(memory_id, tag) values `)
	for i, tag := range tags {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString("(?,?)")
		args = append(args, id, tag)
	}
	_, err := tx.Exec(b.String(), args...)
	return err
}

func deleteTagsTx(tx *sql.Tx, id int64) error {
	_, err := tx.Exec(`delete from memory_tags where memory_id=?`, id)
	return err
}

// ensureTagIndex backfills memory_tags once for databases created before the
// relation existed. The marker lives in meta so a normal open is one SELECT.
func (s *Store) ensureTagIndex() error {
	var v string
	err := s.db.QueryRow(`select v from meta where k='tag_index'`).Scan(&v)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return s.rebuildTagIndex()
}

// rebuildTagIndex drops and repopulates memory_tags from every row that carries
// tags, including superseded and soft-deleted rows. It runs in one write
// transaction, so a crash leaves the old table and the migration marker
// untouched.
func (s *Store) rebuildTagIndex() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`delete from memory_tags`); err != nil {
		return err
	}
	lastID := int64(0)
	for {
		rows, err := tx.Query(`select id, tags from memories
			where tags<>'' and id>? order by id limit 500`, lastID)
		if err != nil {
			return err
		}
		type row struct {
			id   int64
			tags string
		}
		batch := make([]row, 0, 500)
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.id, &r.tags); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, r)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if len(batch) == 0 {
			break
		}
		for _, r := range batch {
			lastID = r.id
			if err := insertTagsTx(tx, r.id, strings.Fields(r.tags)); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(`insert into meta(k,v) values('tag_index','1')
		on conflict(k) do update set v=excluded.v`); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.bumpDataVersion()
	return nil
}

func now() int64 { return time.Now().Unix() }

func normHash(title, body string) string {
	norm := strings.Join(strings.Fields(strings.ToLower(title+"\n"+body)), " ")
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:12])
}

func (s *Store) log(action string, id int64, detail string) {
	s.db.Exec(`insert into events(at, action, memory_id, detail) values(?,?,?,?)`, now(), action, id, detail)
}

func (s *Store) Save(r SaveReq) (mem Mem, dup bool, err error) {
	start := time.Now()
	outcome := "insert"
	defer func() {
		if err != nil {
			outcome = "error"
		}
		metrics.observeOp("save", "save", outcome, time.Since(start))
		metrics.incSaveOutcome(outcome)
	}()
	if strings.TrimSpace(r.Body) == "" {
		return Mem{}, false, errors.New("body is required")
	}
	r.Tags = cleanTags(r.Tags)
	if len(r.Tags) > 12 {
		return Mem{}, false, errors.New("too many tags (max 12)")
	}
	for _, t := range r.Tags {
		if len([]rune(t)) > 32 {
			return Mem{}, false, fmt.Errorf("tag %q is longer than 32 characters", t)
		}
	}
	// Memories are distilled statements, not transcripts. A hard cap keeps one
	// careless write from inflating the index and every later prompt.
	if limit := bodyLimit(r.Kind); len([]rune(r.Body)) > limit {
		return Mem{}, false, fmt.Errorf("body is %d characters; %s memories are capped at %d — distil the statement or use a separate document store",
			len([]rune(r.Body)), defaultStr(r.Kind, "fact"), limit)
	}
	if len([]rune(r.Title)) > 120 {
		return Mem{}, false, errors.New("title is longer than 120 characters; keep it a label")
	}
	kind := defaultStr(r.Kind, "fact")
	tier := defaultStr(r.Tier, defaultTier(kind))
	if !validKind(kind) {
		return Mem{}, false, fmt.Errorf("unknown kind %q", kind)
	}
	hash := normHash(r.Title, r.Body)

	var existing int64
	err = s.rdb.QueryRow(`select id from memories where hash=? and status='active'`, hash).Scan(&existing)
	if err == nil {
		_, err = s.db.Exec(`update memories set last_used_at=?, use_count=use_count+1, importance=max(importance,?) where id=?`,
			now(), clampInt(r.Importance, 1, 5), existing)
		if err != nil {
			return Mem{}, false, err
		}
		s.bumpDataVersion()
		m, gerr := s.Get(existing)
		outcome = "duplicate"
		return m, true, gerr
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Mem{}, false, err
	}

	ts := now()
	occurred := parseTimeOr(r.OccurredAt, 0)
	validFrom := parseTimeOr(r.ValidFrom, ts)
	expires := parseTimeOr(r.ExpiresAt, defaultExpiry(tier, ts))
	payload := "{}"
	if len(r.Payload) > 0 {
		payload = string(r.Payload)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return Mem{}, false, err
	}
	res, err := tx.Exec(`insert into memories(
		kind, tier, subject, slot, title, body, tags, tags_fts, grams, importance, confidence,
		valid_from, occurred_at, created_at, updated_at, expires_at, hash, source, payload)
		values(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		kind, tier, r.Subject, r.Slot, r.Title, r.Body,
		strings.Join(r.Tags, " "), tagsForFTS(r.Tags), gramsForFTS(r.Title, r.Body),
		clampInt(r.Importance, 1, 5), clampInt(r.Confidence, 1, 5),
		validFrom, occurred, ts, ts, expires, hash, r.Source, payload)
	if err != nil {
		tx.Rollback()
		return Mem{}, false, err
	}
	id, _ := res.LastInsertId()
	if err := insertTagsTx(tx, id, r.Tags); err != nil {
		tx.Rollback()
		return Mem{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return Mem{}, false, err
	}
	s.bumpDataVersion()
	s.log("save", id, kind)

	if r.Slot != "" {
		s.supersede(r.Subject, r.Slot, id)
	}
	s.mirrorMarkdown(id)
	m, err := s.Get(id)
	return m, false, err
}

func (s *Store) supersede(subject, slot string, keep int64) {
	rows, err := s.rdb.Query(`select id from memories
		where subject=? and slot=? and id<>? and status='active'`, subject, slot, keep)
	if err != nil {
		return
	}
	var olds []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		olds = append(olds, id)
	}
	rows.Close()
	if len(olds) == 0 {
		return
	}
	tx, err := s.db.Begin()
	if err != nil {
		return
	}
	defer tx.Rollback()
	ts := now()
	for _, id := range olds {
		if _, err := tx.Exec(`update memories set status='superseded', superseded_by=?, valid_to=?, updated_at=? where id=?`,
			keep, ts, ts, id); err != nil {
			return
		}
	}
	if err := tx.Commit(); err != nil {
		return
	}
	s.bumpDataVersion()
	for _, id := range olds {
		s.log("supersede", id, fmt.Sprintf("superseded_by=%d", keep))
	}
}

func (s *Store) Get(id int64) (Mem, error) {
	row := s.rdb.QueryRow(`select id, kind, tier, subject, slot, title, body, tags, importance, confidence,
		status, occurred_at, created_at, updated_at, valid_from, valid_to, expires_at, use_count, last_used_at, source
		from memories where id=?`, id)
	var m Mem
	var tags string
	err := row.Scan(&m.ID, &m.Kind, &m.Tier, &m.Subject, &m.Slot, &m.Title, &m.Body, &tags,
		&m.Importance, &m.Confidence, &m.Status, &m.OccurredAt, &m.CreatedAt, &m.UpdatedAt,
		&m.ValidFrom, &m.ValidTo, &m.ExpiresAt, &m.UseCount, &m.LastUsed, &m.Source)
	if errors.Is(err, sql.ErrNoRows) {
		return Mem{}, errNotFound
	}
	if err != nil {
		return Mem{}, err
	}
	m.Tags = splitTags(tags)
	return m, nil
}

type UpdateReq struct {
	ID         int64    `json:"id"`
	Title      *string  `json:"title"`
	Body       *string  `json:"body"`
	Tags       []string `json:"tags"`
	Importance *int     `json:"importance"`
	Tier       *string  `json:"tier"`
	Kind       *string  `json:"kind"`
	OccurredAt any      `json:"occurred_at"`
	ExpiresAt  any      `json:"expires_at"`
	Status     *string  `json:"status"`
}

func (s *Store) Update(r UpdateReq) (out Mem, err error) {
	start := time.Now()
	defer func() {
		outcome := "ok"
		if err != nil {
			outcome = "error"
		}
		metrics.observeOp("update", "update", outcome, time.Since(start))
	}()
	m, err := s.Get(r.ID)
	if err != nil {
		return Mem{}, err
	}
	if r.Title != nil {
		m.Title = *r.Title
	}
	if r.Body != nil {
		m.Body = *r.Body
	}
	if r.Tags != nil {
		m.Tags = r.Tags
	}
	if r.Importance != nil {
		m.Importance = clampInt(*r.Importance, 1, 5)
	}
	if r.Tier != nil {
		m.Tier = *r.Tier
	}
	if r.Kind != nil && validKind(*r.Kind) {
		m.Kind = *r.Kind
	}
	if r.OccurredAt != nil {
		m.OccurredAt = parseTimeOr(r.OccurredAt, m.OccurredAt)
	}
	if r.ExpiresAt != nil {
		m.ExpiresAt = parseTimeOr(r.ExpiresAt, m.ExpiresAt)
	}
	if r.Status != nil {
		m.Status = *r.Status
	}
	clean := cleanTags(m.Tags)
	tx, err := s.db.Begin()
	if err != nil {
		return Mem{}, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`update memories set title=?, body=?, tags=?, tags_fts=?, grams=?, importance=?, tier=?, kind=?,
		occurred_at=?, expires_at=?, status=?, updated_at=?, hash=? where id=?`,
		m.Title, m.Body, strings.Join(clean, " "), tagsForFTS(clean),
		gramsForFTS(m.Title, m.Body), m.Importance, m.Tier, m.Kind,
		m.OccurredAt, m.ExpiresAt, m.Status, now(), normHash(m.Title, m.Body), m.ID); err != nil {
		return Mem{}, err
	}
	if err = deleteTagsTx(tx, m.ID); err != nil {
		return Mem{}, err
	}
	if err = insertTagsTx(tx, m.ID, clean); err != nil {
		return Mem{}, err
	}
	if err = tx.Commit(); err != nil {
		return Mem{}, err
	}
	s.bumpDataVersion()
	s.log("update", m.ID, "")
	s.mirrorMarkdown(m.ID)
	return s.Get(m.ID)
}

type Hit struct {
	Mem
	Score float64 `json:"score"`
}

const (
	// defaultPage and maxPage keep one recall from flooding a context window.
	defaultPage = 6
	maxPage     = 20
	// previewChars bounds each hit; answerBudget bounds the whole page.
	previewChars = 120
	answerBudget = 3500
	// maxCandidateRows caps one page's rerank working set. Deep offsets are
	// already discouraged by the hint; this keeps a hostile offset from
	// materialising the whole tenant.
	maxCandidateRows = 1000
)

func (s *Store) Search(req SearchReq) (SearchResult, error) {
	start := time.Now()
	ok := false
	defer func() {
		outcome := "error"
		if ok {
			outcome = "ok"
		}
		metrics.observeOp("recall", "search", outcome, time.Since(start))
	}()
	if req.Limit <= 0 {
		req.Limit = defaultPage
	}
	if req.Limit > maxPage {
		req.Limit = maxPage
	}
	if req.Offset < 0 {
		req.Offset = 0
	}
	match, _ := ftsQuery(req.Query)
	axis := req.Axis
	if axis == "" {
		axis = "created"
	}
	timeCol := "m.created_at"
	switch axis {
	case "occurred":
		timeCol = "coalesce(nullif(m.occurred_at,0),m.created_at)"
	case "valid":
		timeCol = "m.valid_from"
	}

	// The FTS predicate lives in its own CTE; the outer WHERE keeps only the
	// filters that apply to the memory row. That split lets one statement
	// return the page and its exact total via count(*) over ().
	var where []string
	var args []any
	if len(req.Kinds) > 0 {
		where = append(where, "m.kind in ("+placeholders(len(req.Kinds))+")")
		for _, k := range req.Kinds {
			args = append(args, k)
		}
	}
	if len(req.Tiers) > 0 {
		where = append(where, "m.tier in ("+placeholders(len(req.Tiers))+")")
		for _, t := range req.Tiers {
			args = append(args, t)
		}
	}
	if len(req.Tags) > 0 {
		// memory_tags is maintained on every status/tag change, so this probe
		// uses the (tag, memory_id) index instead of scanning the padded tag
		// string of every active row. Multiple tags are AND-ed: a filter that
		// widens with every value is useless for cutting a result set down.
		for _, t := range req.Tags {
			tok := tagToken(t)
			if tok == "" {
				continue
			}
			where = append(where, "m.id in (select memory_id from memory_tags where tag=?)")
			args = append(args, tok)
		}
	}
	status := defaultStr(req.Status, "active")
	if status != "any" {
		where = append(where, "m.status = ?")
		args = append(args, status)
	}
	if req.Since > 0 {
		where = append(where, timeCol+" >= ?")
		args = append(args, req.Since)
	}
	if req.Until > 0 {
		where = append(where, timeCol+" <= ?")
		args = append(args, req.Until)
	}

	selectCols := `m.id, m.kind, m.tier, m.subject, m.slot, m.title, substr(m.body,1,400), m.tags,
		m.importance, m.status, m.occurred_at, m.created_at, m.valid_from, m.valid_to, m.expires_at, m.use_count, m.last_used_at`
	queryStart := time.Now()
	// Count and page are separate statements, so a concurrent write can land
	// between them. A read transaction would make total and hits share one
	// snapshot, but the extra begin/commit on every recall costs more than the
	// rare one-row skew is worth.
	total, err := s.countSearch(match, where, args)
	if err != nil {
		return SearchResult{}, err
	}
	var rows *sql.Rows
	if match != "" {
		// CROSS JOIN pins the FTS table as the outer loop. Left to itself the
		// planner can drive from mem_status and rescan mem_fts once per active
		// row, turning a 6 ms page into 1.7 s on a 20k corpus.
		ftsWhere := append([]string{"m.id=f.rowid", "mem_fts match ?"}, where...)
		q := `select ` + selectCols + `, bm25(mem_fts, 3.0, 1.0, 10.0, 0.5) as rank
		from mem_fts f cross join memories m
		where ` + strings.Join(ftsWhere, " and ") + `
		order by rank limit ?`
		qargs := make([]any, 0, len(args)+3)
		qargs = append(qargs, match)
		qargs = append(qargs, args...)
		qargs = append(qargs, fetchRows(req))
		rows, err = s.rdb.Query(q, qargs...)
	} else {
		whereSQL := ""
		if len(where) > 0 {
			whereSQL = " where " + strings.Join(where, " and ")
		}
		q := `select ` + selectCols + `, 0.0 as rank
			from memories m` + whereSQL + `
			order by m.importance desc, ` + timeCol + ` desc limit ?`
		qargs := make([]any, 0, len(args)+2)
		qargs = append(qargs, args...)
		qargs = append(qargs, fetchRows(req))
		rows, err = s.rdb.Query(q, qargs...)
	}
	if err != nil {
		return SearchResult{}, err
	}
	defer rows.Close()

	// Non-nil so an empty page serialises as [] rather than null; clients
	// iterate this without a null check.
	hits := []Hit{}
	t := now()
	for rows.Next() {
		var h Hit
		var tags string
		var rank float64
		if err := rows.Scan(&h.ID, &h.Kind, &h.Tier, &h.Subject, &h.Slot, &h.Title, &h.Body, &tags,
			&h.Importance, &h.Status, &h.OccurredAt, &h.CreatedAt, &h.ValidFrom, &h.ValidTo,
			&h.ExpiresAt, &h.UseCount, &h.LastUsed, &rank); err != nil {
			return SearchResult{}, err
		}
		h.Tags = splitTags(tags)
		h.Score = rank
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return SearchResult{}, err
	}
	candidateCount := len(hits)
	metrics.observePhase("query", time.Since(queryStart))

	rerankStart := time.Now()
	// Rerank the FTS candidate set. Tags are the agent's own mnemonics, so a
	// row whose tags cover the query is deliberately placed above rows that
	// only mention the words in their text: tag coverage is a tier, the blend
	// of bm25, recency, importance and reuse only orders within a tier.
	terms := queryTerms(req.Query)
	var minRank, maxRank float64
	if len(hits) > 0 {
		minRank, maxRank = hits[0].Score, hits[0].Score
		for _, h := range hits {
			if h.Score < minRank {
				minRank = h.Score
			}
			if h.Score > maxRank {
				maxRank = h.Score
			}
		}
	}
	for i := range hits {
		h := &hits[i]
		norm := 0.0
		if maxRank > minRank {
			norm = (maxRank - h.Score) / (maxRank - minRank)
		}
		age := float64(t-maxInt64(h.OccurredAt, h.CreatedAt)) / 86400
		half := halfLife(h.Tier)
		rec := exp(-age / half)
		imp := float64(h.Importance) / 5
		use := minFloat(float64(h.UseCount)/10, 1)
		base := 0.45*norm + 0.25*rec + 0.20*imp + 0.10*use

		if req.Query == "" {
			// No FTS pass, so there is nothing to tier against; the score is
			// only the ordering key for this listing.
			h.Score = base
			h.Via = "time"
			if len(req.Tags) > 0 {
				h.Via = "tag"
			}
		} else {
			// Cap the text tier at 0.45 so any tag-covered row outranks every
			// body-only row, whatever its freshness or importance.
			h.Score = base * 0.45
			h.Via = "text"
			if len(terms) > 0 {
				switch covered := tagHits(terms, h.Tags); {
				case covered == len(terms):
					h.Score += 1.0
					h.Via = "tag"
				case covered > 0:
					h.Score += 0.6
					h.Via = "tag+text"
				}
			}
		}
		h.Preview = preview(h.Title, h.Body, previewChars)
		h.Body = ""
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	// Rerank before applying the offset: the SQL window is ordered by bm25,
	// but the returned page is ordered by the blended score. Slicing the SQL
	// window first lets a row from page 1 reappear on page 2.
	if req.Offset >= len(hits) {
		hits = []Hit{}
	} else {
		hits = hits[req.Offset:]
	}
	if len(hits) > req.Limit {
		hits = hits[:req.Limit]
	}
	hits, budgetUsed, truncated := selectWithinBudget(hits, answerBudget)
	metrics.observePhase("rerank", time.Since(rerankStart))

	if len(hits) > 0 {
		touchStart := time.Now()
		ids := make([]int64, 0, len(hits))
		for _, h := range hits {
			ids = append(ids, h.ID)
		}
		s.touch(ids)
		metrics.observePhase("touch", time.Since(touchStart))
	}
	tagStart := time.Now()
	counts, err := s.tagCounts(req.Tags)
	metrics.observePhase("tag_counts", time.Since(tagStart))
	if err != nil {
		return SearchResult{}, err
	}
	res := SearchResult{
		Hits:        hits,
		Total:       total,
		Offset:      req.Offset,
		HasMore:     req.Offset+len(hits) < total,
		Truncated:   truncated,
		BudgetUsed:  budgetUsed,
		BudgetLimit: answerBudget,
		TagCounts:   counts,
	}
	res.Hint = pageHint(res)
	metrics.observeSearch(candidateCount, len(hits), truncated, len(hits) == 0)
	for _, h := range hits {
		metrics.incVia(h.Via)
	}
	ok = true
	return res, nil
}

func fetchRows(req SearchReq) int {
	n := req.Offset + req.Limit*candidatesMul
	if n > maxCandidateRows {
		n = maxCandidateRows
	}
	return n
}

// countSearch returns the exact total for the active filters. The CROSS JOIN
// keeps the FTS table as the outer loop; without it the planner can probe the
// virtual table once per active memory and turn a millisecond count into
// seconds on a 20k corpus.
func (s *Store) countSearch(match string, where []string, args []any) (int, error) {
	var n int
	if match != "" {
		w := append([]string{"m.id=f.rowid", "mem_fts match ?"}, where...)
		qargs := make([]any, 0, len(args)+1)
		qargs = append(qargs, match)
		qargs = append(qargs, args...)
		q := `select count(*) from mem_fts f cross join memories m where ` + strings.Join(w, " and ")
		if err := s.rdb.QueryRow(q, qargs...).Scan(&n); err != nil {
			return 0, err
		}
		return n, nil
	}
	q := `select count(*) from memories m`
	if len(where) > 0 {
		q += ` where ` + strings.Join(where, " and ")
	}
	if err := s.rdb.QueryRow(q, args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// tagCounts returns the active population of each requested tag. It ignores
// the query and the other filters on purpose: the caller is deciding whether
// a tag is worth narrowing by, so the number must describe the tag itself.
func (s *Store) tagCounts(tags []string) ([]TagCount, error) {
	if len(tags) == 0 {
		return nil, nil
	}
	type requested struct {
		label string
		token string
	}
	reqs := make([]requested, 0, len(tags))
	seen := map[string]bool{}
	for _, t := range tags {
		tok := tagToken(t)
		if tok == "" || seen[tok] {
			continue
		}
		seen[tok] = true
		reqs = append(reqs, requested{label: t, token: tok})
	}
	if len(reqs) == 0 {
		return nil, nil
	}
	args := make([]any, len(reqs))
	for i, r := range reqs {
		args[i] = r.token
	}
	rows, err := s.rdb.Query(`select t.tag, count(*) from memory_tags t
		join memories m on m.id=t.memory_id
		where m.status='active' and t.tag in (`+placeholders(len(reqs))+`) group by t.tag`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var tag string
		var n int
		if err := rows.Scan(&tag, &n); err != nil {
			return nil, err
		}
		counts[tag] = n
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]TagCount, 0, len(reqs))
	for _, r := range reqs {
		out = append(out, TagCount{Tag: r.label, Count: counts[r.token]})
	}
	return out, nil
}

// pageHint nudges the caller toward narrowing instead of paging. It fires on
// the second page onward and whenever the candidate set is large.
func pageHint(r SearchResult) string {
	if r.Offset >= defaultPage {
		return "已经在翻页：翻得越多，上下文里堆积的低相关结果越多。建议改为加 tag、缩小 since 时间窗，或换更具体的关键词；确实要翻时一页 6 条就够。"
	}
	if r.Total > r.Offset+len(r.Hits) {
		return fmt.Sprintf("命中 %d 条，本页 %d 条。先用这一页；不够就加 tag 或 since 缩小范围，连续翻页会挤占上下文。",
			r.Total, len(r.Hits))
	}
	if r.Truncated {
		return "结果超出单页预算，已截断。缩小范围比继续翻页更省上下文。"
	}
	return ""
}

// estimateHit approximates the serialised size of one hit; memory text is
// mostly CJK, so bytes are a fair proxy for what will hit the context window.
func estimateHit(h Hit) int {
	return 60 + len(h.Title) + len(h.Preview) + 12*len(h.Tags)
}

// selectWithinBudget spends the page budget in rank order. An oversized hit
// skips itself instead of evicting every shorter hit behind it, and a page
// that matched something always returns at least its top hit whole: an empty
// answer reads as "no such memory", while a sentence cut in half claims
// something the memory never said.
func selectWithinBudget(hits []Hit, budget int) ([]Hit, int, bool) {
	kept := make([]Hit, 0, len(hits))
	used := 0
	skipped := false
	for _, h := range hits {
		n := estimateHit(h)
		if used+n > budget {
			skipped = true
			continue
		}
		kept = append(kept, h)
		used += n
	}
	if len(kept) == 0 && len(hits) > 0 {
		kept = append(kept, hits[0])
		used = estimateHit(hits[0])
		skipped = true
	}
	return kept, used, skipped
}

type TimelineEntry struct {
	ID    int64  `json:"id"`
	At    int64  `json:"at"`
	Kind  string `json:"k"`
	Tier  string `json:"tier"`
	Title string `json:"title"`
	Slot  string `json:"slot,omitempty"`
}

func (s *Store) Timeline(from, to int64, axis string, kinds []string, limit int) ([]TimelineEntry, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	col := "created_at"
	switch axis {
	case "occurred":
		col = "coalesce(nullif(occurred_at,0),created_at)"
	case "valid":
		col = "valid_from"
	}
	q := `select id, ` + col + ` as at, kind, tier, title, slot from memories where status='active'`
	var args []any
	if from > 0 {
		q += ` and ` + col + ` >= ?`
		args = append(args, from)
	}
	if to > 0 {
		q += ` and ` + col + ` <= ?`
		args = append(args, to)
	}
	if len(kinds) > 0 {
		q += ` and kind in (` + placeholders(len(kinds)) + `)`
		for _, k := range kinds {
			args = append(args, k)
		}
	}
	q += ` order by ` + col + ` desc limit ?`
	args = append(args, limit)
	rows, err := s.rdb.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TimelineEntry{}
	for rows.Next() {
		var e TimelineEntry
		if err := rows.Scan(&e.ID, &e.At, &e.Kind, &e.Tier, &e.Title, &e.Slot); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

type DeltaBucket struct {
	Bucket string         `json:"bucket"`
	Counts map[string]int `json:"counts"`
}

type DeltaRes struct {
	Since      int64          `json:"since"`
	Until      int64          `json:"until"`
	Buckets    []DeltaBucket  `json:"buckets"`
	Actions    map[string]int `json:"actions"`
	NewCount   int            `json:"new"`
	Superseded int            `json:"superseded"`
	Archived   int            `json:"archived"`
	Expired    int            `json:"expired"`
}

func (s *Store) Delta(since, until int64, bucket string) (DeltaRes, error) {
	if until == 0 {
		until = now()
	}
	fmtCol := "%Y-%m-%d"
	if bucket == "hour" {
		fmtCol = "%Y-%m-%dT%H:00"
	} else if bucket == "week" {
		fmtCol = "%Y-W%W"
	}
	res := DeltaRes{Since: since, Until: until, Actions: map[string]int{}}
	if since == 0 {
		since = until - 7*86400
	}
	rows, err := s.rdb.Query(`select strftime(?, coalesce(nullif(occurred_at,0),created_at), 'unixepoch') d,
		kind, count(*) from memories
		where coalesce(nullif(occurred_at,0),created_at) between ? and ?
		group by d, kind order by d`, fmtCol, since, until)
	if err != nil {
		return res, err
	}
	idx := map[string]int{}
	for rows.Next() {
		var d, kind string
		var n int
		if err := rows.Scan(&d, &kind, &n); err != nil {
			rows.Close()
			return res, err
		}
		i, ok := idx[d]
		if !ok {
			idx[d] = len(res.Buckets)
			res.Buckets = append(res.Buckets, DeltaBucket{Bucket: d, Counts: map[string]int{}})
			i = len(res.Buckets) - 1
		}
		res.Buckets[i].Counts[kind] = n
		res.NewCount += n
	}
	rows.Close()

	evRows, err := s.rdb.Query(`select action, count(*) from events where at between ? and ? group by action`, since, until)
	if err != nil {
		return res, err
	}
	for evRows.Next() {
		var a string
		var n int
		evRows.Scan(&a, &n)
		res.Actions[a] = n
		switch a {
		case "supersede":
			res.Superseded = n
		case "archive":
			res.Archived = n
		case "expire":
			res.Expired = n
		}
	}
	evRows.Close()
	return res, nil
}

type MergeReq struct {
	IDs        []int64  `json:"ids"`
	Title      string   `json:"title"`
	Body       string   `json:"body"`
	Tags       []string `json:"tags"`
	Kind       string   `json:"kind"`
	Tier       string   `json:"tier"`
	Importance int      `json:"importance"`
}

func (s *Store) Merge(r MergeReq) (Mem, error) {
	if len(r.IDs) < 2 && r.Body == "" {
		return Mem{}, errors.New("merge needs at least two ids or an explicit body")
	}
	var parts []string
	var tags []string
	kind, tier, imp := "", "", 0
	for _, id := range r.IDs {
		m, err := s.Get(id)
		if err != nil {
			return Mem{}, fmt.Errorf("id %d: %w", id, err)
		}
		parts = append(parts, m.Title+"\n"+m.Body)
		tags = append(tags, m.Tags...)
		if kind == "" {
			kind = m.Kind
		}
		if tier == "" {
			tier = m.Tier
		}
		if m.Importance > imp {
			imp = m.Importance
		}
	}
	body := r.Body
	if body == "" {
		body = strings.Join(parts, "\n\n---\n\n")
	}
	if r.Title != "" {
		body = r.Title + "\n" + body
	}
	saved, _, err := s.Save(SaveReq{
		Kind:       defaultStr(r.Kind, defaultStr(kind, "fact")),
		Tier:       defaultStr(r.Tier, defaultStr(tier, "long")),
		Title:      r.Title,
		Body:       body,
		Tags:       append(tags, r.Tags...),
		Importance: defaultInt(r.Importance, imp),
		Source:     "merge",
	})
	if err != nil {
		return Mem{}, err
	}
	for _, id := range r.IDs {
		if id == saved.ID {
			continue
		}
		s.db.Exec(`update memories set status='superseded', superseded_by=?, valid_to=?, updated_at=? where id=?`,
			saved.ID, now(), now(), id)
		s.log("merge", id, fmt.Sprintf("merged_into=%d", saved.ID))
		s.removeMarkdown(id)
	}
	return saved, nil
}

// Supersede marks older rows as replaced by a newer one. Unlike Forget this
// keeps them visible to historical queries: the row survives with an end date
// and a pointer to its replacement.
func (s *Store) Supersede(ids []int64, by int64) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	ts := now()
	n := 0
	for _, id := range ids {
		if id == by {
			continue
		}
		res, err := s.db.Exec(`update memories
			set status='superseded', superseded_by=?, valid_to=?, updated_at=?
			where id=? and status='active'`, by, ts, ts, id)
		if err != nil {
			return n, err
		}
		if affected, _ := res.RowsAffected(); affected > 0 {
			n++
			s.log("supersede", id, fmt.Sprintf("superseded_by=%d", by))
			s.removeMarkdown(id)
		}
	}
	if n > 0 {
		s.bumpDataVersion()
	}
	return n, nil
}

func (s *Store) Forget(ids []int64, hard bool) (n int, err error) {
	start := time.Now()
	defer func() {
		outcome := "ok"
		if err != nil {
			outcome = "error"
		}
		metrics.observeOp("forget", "forget", outcome, time.Since(start))
	}()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	ts := now()
	for _, id := range ids {
		var res sql.Result
		if hard {
			res, err = tx.Exec(`delete from memories where id=?`, id)
		} else {
			res, err = tx.Exec(`update memories set status='deleted', updated_at=? where id=?`, ts, id)
		}
		if err != nil {
			return n, err
		}
		affected, _ := res.RowsAffected()
		n += int(affected)
		if hard {
			if err := deleteTagsTx(tx, id); err != nil {
				return n, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return n, err
	}
	if n > 0 {
		s.bumpDataVersion()
	}
	for _, id := range ids {
		if hard {
			s.log("forget", id, "hard")
			s.removeMarkdown(id)
		} else {
			s.log("forget", id, "soft")
		}
	}
	return n, nil
}

func (s *Store) Profile(coreLimit, factLimit int) (out map[string][]Mem, err error) {
	start := time.Now()
	defer func() {
		outcome := "ok"
		if err != nil {
			outcome = "error"
		}
		metrics.observeOp("recall", "profile", outcome, time.Since(start))
	}()
	if coreLimit <= 0 {
		coreLimit = 8
	}
	if factLimit <= 0 {
		factLimit = 8
	}
	out = map[string][]Mem{}
	for _, key := range []string{"pref", "fact", "task"} {
		limit := factLimit
		if key == "pref" {
			limit = coreLimit
		}
		rows, err := s.rdb.Query(`select id, kind, tier, subject, slot, title, body, tags, importance, confidence,
			status, occurred_at, created_at, updated_at, valid_from, valid_to, expires_at, use_count, last_used_at, source
			from memories where status='active' and kind=?
			order by importance desc, last_used_at desc, created_at desc limit ?`, key, limit)
		if err != nil {
			return out, err
		}
		list := []Mem{}
		for rows.Next() {
			var m Mem
			var tags string
			if err := rows.Scan(&m.ID, &m.Kind, &m.Tier, &m.Subject, &m.Slot, &m.Title, &m.Body, &tags,
				&m.Importance, &m.Confidence, &m.Status, &m.OccurredAt, &m.CreatedAt, &m.UpdatedAt,
				&m.ValidFrom, &m.ValidTo, &m.ExpiresAt, &m.UseCount, &m.LastUsed, &m.Source); err != nil {
				rows.Close()
				return out, err
			}
			m.Tags = splitTags(tags)
			m.Preview = preview(m.Title, m.Body, 180)
			m.Body = ""
			list = append(list, m)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return out, err
		}
		rows.Close()
		out[key] = list
	}
	return out, nil
}

// TagStat is one tag in the tenant's vocabulary, with the number of active
// memories carrying it and the latest time any of them was written or read.
type TagStat struct {
	Tag        string `json:"tag"`
	Count      int    `json:"count"`
	LastUsedAt int64  `json:"last_used_at,omitempty"`
}

// TagSummary is the paginated tag digest returned by Scope="tags" and folded
// into initialize. Total counts distinct tags before the limit is applied.
type TagSummary struct {
	Tags  []TagStat `json:"tags"`
	Total int       `json:"total"`
}

// TagDigest aggregates tags on active memories. A new session can read the
// vocabulary earlier sessions used without paging through memories. The full
// digest is cached per dataVersion; callers slice it to their limit, so the
// per-request initialize path does not rescan the tenant.
func (s *Store) TagDigest(limit int) (out TagSummary, err error) {
	start := time.Now()
	defer func() {
		outcome := "ok"
		if err != nil {
			outcome = "error"
		}
		metrics.observeOp("recall", "tags", outcome, time.Since(start))
	}()
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	all, err := s.tagDigestCached()
	if err != nil {
		return TagSummary{}, err
	}
	n := limit
	if n > len(all.Tags) {
		n = len(all.Tags)
	}
	tags := make([]TagStat, n)
	copy(tags, all.Tags[:n])
	return TagSummary{Tags: tags, Total: all.Total}, nil
}

func (s *Store) tagDigestCached() (TagSummary, error) {
	waited := false
	for {
		version := s.dataVersion.Load()
		s.digestMu.Lock()
		if s.digestValid && s.digestVer == version && s.digestWait == nil {
			val := s.digestVal
			s.digestMu.Unlock()
			if !waited {
				metrics.observeDigest(0, "hit")
			}
			return val, nil
		}
		if s.digestWait != nil {
			ch := s.digestWait
			s.digestMu.Unlock()
			metrics.observeDigest(0, "coalesced")
			waited = true
			<-ch
			continue
		}
		ch := make(chan struct{})
		s.digestWait = ch
		s.digestMu.Unlock()

		start := time.Now()
		val, err := s.tagDigestAll()
		elapsed := time.Since(start)

		s.digestMu.Lock()
		if err == nil {
			s.digestVal = val
			s.digestVer = version
			s.digestValid = true
		}
		s.digestWait = nil
		close(ch)
		s.digestMu.Unlock()
		metrics.observeDigest(elapsed, "miss")
		return val, err
	}
}

// tagDigestAll reads the relation rather than splitting the padded string of
// every memory. It runs only on a cache miss, so even a cold tenant pays it
// once per structural write at most.
func (s *Store) tagDigestAll() (TagSummary, error) {
	rows, err := s.rdb.Query(`select t.tag, m.last_used_at, m.updated_at, m.created_at
		from memory_tags t join memories m on m.id = t.memory_id
		where m.status='active'`)
	if err != nil {
		return TagSummary{}, err
	}
	defer rows.Close()

	type tagAgg struct {
		count  int
		latest int64
	}
	seen := map[string]*tagAgg{}
	for rows.Next() {
		var tag string
		var lastUsed, updated, created int64
		if err := rows.Scan(&tag, &lastUsed, &updated, &created); err != nil {
			return TagSummary{}, err
		}
		latest := lastUsed
		if updated > latest {
			latest = updated
		}
		if created > latest {
			latest = created
		}
		a := seen[tag]
		if a == nil {
			a = &tagAgg{}
			seen[tag] = a
		}
		a.count++
		if latest > a.latest {
			a.latest = latest
		}
	}
	if err := rows.Err(); err != nil {
		return TagSummary{}, err
	}

	out := make([]TagStat, 0, len(seen))
	for tag, a := range seen {
		out = append(out, TagStat{
			Tag:        strings.ReplaceAll(tag, "_", " "),
			Count:      a.count,
			LastUsedAt: a.latest,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		if out[i].LastUsedAt != out[j].LastUsedAt {
			return out[i].LastUsedAt > out[j].LastUsedAt
		}
		return out[i].Tag < out[j].Tag
	})
	return TagSummary{Tags: out, Total: len(out)}, nil
}

func (s *Store) Archive(ids []int64, reason string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		return 0, err
	}
	defer enc.Close()

	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	ts := now()
	n := 0
	ins, err := tx.Prepare(`insert into archived(kind, tier, subject, slot, title, tags, importance,
		valid_from, valid_to, occurred_at, created_at, archived_at, reason, orig_bytes, blob)
		values(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer ins.Close()
	del, err := tx.Prepare(`delete from memories where id=?`)
	if err != nil {
		return 0, err
	}
	defer del.Close()
	delTags, err := tx.Prepare(`delete from memory_tags where memory_id=?`)
	if err != nil {
		return 0, err
	}
	defer delTags.Close()
	ev, err := tx.Prepare(`insert into events(at, action, memory_id, detail) values(?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer ev.Close()

	for _, id := range ids {
		var m Mem
		var tags string
		err := tx.QueryRow(`select id, kind, tier, subject, slot, title, body, tags, importance,
			valid_from, valid_to, occurred_at, created_at from memories where id=?`, id).
			Scan(&m.ID, &m.Kind, &m.Tier, &m.Subject, &m.Slot, &m.Title, &m.Body, &tags,
				&m.Importance, &m.ValidFrom, &m.ValidTo, &m.OccurredAt, &m.CreatedAt)
		if err != nil {
			continue
		}
		m.Tags = splitTags(tags)
		raw, _ := json.Marshal(m)
		blob := enc.EncodeAll(raw, nil)
		if _, err := ins.Exec(m.Kind, m.Tier, m.Subject, m.Slot, m.Title, tags, m.Importance,
			m.ValidFrom, m.ValidTo, m.OccurredAt, m.CreatedAt, ts, reason, len(raw), blob); err != nil {
			continue
		}
		if _, err := del.Exec(id); err != nil {
			continue
		}
		delTags.Exec(id)
		ev.Exec(ts, "archive", id, reason)
		n++
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if n > 0 {
		s.bumpDataVersion()
	}
	if s.markdown {
		for _, id := range ids {
			s.removeMarkdown(id)
		}
	}
	return n, nil
}

func (s *Store) Expire(nowTs int64) (int, error) {
	rows, err := s.db.Query(`select id from memories where expires_at>0 and expires_at<=? and status='active'`, nowTs)
	if err != nil {
		return 0, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	if len(ids) == 0 {
		return 0, nil
	}
	n, err := s.Archive(ids, "ttl")
	if err != nil {
		return n, err
	}
	s.log("expire", 0, fmt.Sprintf("count=%d", n))
	return n, nil
}

func (s *Store) Restore(archiveID int64) (Mem, error) {
	var blob []byte
	var kind, tier, subject, slot, title, tags string
	var imp int
	var vf, vt, occ, created int64
	err := s.db.QueryRow(`select kind, tier, subject, slot, title, tags, importance, valid_from, valid_to,
		occurred_at, created_at, blob from archived where id=?`, archiveID).
		Scan(&kind, &tier, &subject, &slot, &title, &tags, &imp, &vf, &vt, &occ, &created, &blob)
	if err != nil {
		return Mem{}, err
	}
	dec, err := zstd.NewReader(nil)
	if err != nil {
		return Mem{}, err
	}
	defer dec.Close()
	raw, err := dec.DecodeAll(blob, nil)
	if err != nil {
		return Mem{}, err
	}
	var m Mem
	if err := json.Unmarshal(raw, &m); err != nil {
		return Mem{}, err
	}
	mem, _, err := s.Save(SaveReq{
		Kind: kind, Tier: tier, Subject: subject, Slot: slot, Title: title, Body: m.Body,
		Tags: splitTags(tags), Importance: imp, OccurredAt: occ, ValidFrom: vf, Source: "restore",
	})
	if err != nil {
		return Mem{}, err
	}
	s.db.Exec(`delete from archived where id=?`, archiveID)
	s.log("restore", mem.ID, fmt.Sprintf("archive_id=%d", archiveID))
	return mem, nil
}

// StatsSnapshot writes today's counters into the local stats table and prunes
// everything older than retention, so a daily report can read them without
// touching the memory rows.
func (s *Store) StatsSnapshot(reads, writes, searches, hits int64) error {
	day := time.Now().Format("2006-01-02")
	_, err := s.db.Exec(`insert into stats_daily(day, reads, writes, searches, hits, updated_at)
		values(?,?,?,?,?,?)
		on conflict(day) do update set
			reads=reads+excluded.reads, writes=writes+excluded.writes,
			searches=searches+excluded.searches, hits=hits+excluded.hits,
			updated_at=excluded.updated_at`,
		day, reads, writes, searches, hits, now())
	if err != nil {
		return err
	}
	cutoff := time.Now().AddDate(0, 0, -2).Format("2006-01-02")
	_, err = s.db.Exec(`delete from stats_daily where day < ?`, cutoff)
	return err
}

// DailyStats returns the retained per-day counters, newest first.
func (s *Store) DailyStats(days int) ([]map[string]any, error) {
	if days <= 0 || days > 2 {
		days = 2
	}
	rows, err := s.rdb.Query(`select day, reads, writes, searches, hits from stats_daily order by day desc limit ?`, days)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var day string
		var r, w, se, h int64
		if err := rows.Scan(&day, &r, &w, &se, &h); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"day": day, "reads": r, "writes": w, "searches": se, "hits": h})
	}
	return out, rows.Err()
}

func (s *Store) Stats() (map[string]any, error) {
	out := map[string]any{}
	var active, archived, events, tagRows, bytes int64
	s.db.QueryRow(`select count(*) from memories where status='active'`).Scan(&active)
	s.db.QueryRow(`select count(*) from archived`).Scan(&archived)
	s.db.QueryRow(`select count(*) from events`).Scan(&events)
	s.db.QueryRow(`select count(*) from memory_tags`).Scan(&tagRows)
	bytes = diskUsage(s.path)
	out["active"] = active
	out["archived"] = archived
	out["events"] = events
	out["tag_rows"] = tagRows
	out["db_bytes"] = bytes
	out["path"] = s.path
	return out, nil
}

// diskUsage sums the main database plus its WAL and shared-memory files, which
// is the number that matters on a small volume.
func diskUsage(path string) int64 {
	var total int64
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if fi, err := os.Stat(path + suffix); err == nil {
			total += fi.Size()
		}
	}
	return total
}

func (s *Store) Maint(op string) (map[string]any, error) {
	res := map[string]any{"op": op}
	switch op {
	case "expire":
		n, err := s.Expire(now())
		res["expired"] = n
		return res, err
	case "optimize":
		_, err := s.db.Exec(`insert into mem_fts(mem_fts) values('optimize')`)
		res["optimized"] = err == nil
		return res, err
	case "checkpoint":
		_, err := s.db.Exec(`pragma wal_checkpoint(truncate)`)
		res["checkpoint"] = err == nil
		return res, err
	case "vacuum":
		tmp := s.path + ".vac"
		os.Remove(tmp)
		if _, err := s.db.Exec(`pragma wal_checkpoint(truncate)`); err != nil {
			return res, err
		}
		if _, err := s.db.Exec(`vacuum into ?`, tmp); err != nil {
			return res, err
		}
		before := diskUsage(s.path)
		s.db.Close()
		s.rdb.Close()
		// The WAL and shm belong to the pre-vacuum file; leaving them next to
		// the new one would attach stale pages to a fresh database.
		for _, suffix := range []string{"-wal", "-shm"} {
			os.Remove(s.path + suffix)
		}
		if err := os.Rename(tmp, s.path); err != nil {
			return res, err
		}
		dsn := "file:" + fileURI(s.path) + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(8000)"
		db, err := sql.Open(driverName, dsn)
		if err != nil {
			return res, err
		}
		db.SetMaxOpenConns(1)
		rdb, err := sql.Open(driverName, "file:"+fileURI(s.path)+"?_pragma=busy_timeout(5000)&mode=ro")
		if err != nil {
			return res, err
		}
		rdb.SetMaxOpenConns(6)
		s.db, s.rdb = db, rdb
		res["bytes_before"] = before
		res["bytes_after"] = diskUsage(s.path)
		res["vacuumed"] = true
		return res, nil
	case "dedupe":
		rows, err := s.db.Query(`select hash, group_concat(id) from memories where status='active' group by hash having count(*)>1`)
		if err != nil {
			return res, err
		}
		var groups int
		for rows.Next() {
			var h, ids string
			rows.Scan(&h, &ids)
			groups++
		}
		rows.Close()
		res["dup_groups"] = groups
		return res, nil
	case "tags":
		if err := s.rebuildTagIndex(); err != nil {
			return res, err
		}
		var active, tagRows int
		s.db.QueryRow(`select count(*) from memories where status='active' and tags<>''`).Scan(&active)
		s.db.QueryRow(`select count(*) from memory_tags`).Scan(&tagRows)
		res["rebuilt"] = true
		res["active_with_tags"] = active
		res["tag_rows"] = tagRows
		return res, nil
	}
	return res, fmt.Errorf("unknown op %q", op)
}

func (s *Store) mirrorMarkdown(id int64) {
	if !s.markdown {
		return
	}
	m, err := s.Get(id)
	if err != nil {
		return
	}
	dir := filepath.Join(s.dir, "markdown", m.Kind)
	os.MkdirAll(dir, 0o750)
	name := fmt.Sprintf("%06d-%s.md", m.ID, slug(m.Title, m.Body))
	body := fmt.Sprintf("---\nid: %d\nkind: %s\ntier: %s\ntags: %s\nimportance: %d\ncreated_at: %s\noccurred_at: %s\nvalid_from: %s\nvalid_to: %s\n---\n\n# %s\n\n%s\n",
		m.ID, m.Kind, m.Tier, strings.Join(m.Tags, ", "), m.Importance,
		fmtTime(m.CreatedAt), fmtTime(m.OccurredAt), fmtTime(m.ValidFrom), fmtTime(m.ValidTo),
		defaultStr(m.Title, m.Kind), m.Body)
	os.WriteFile(filepath.Join(dir, name), []byte(body), 0o640)
}

func (s *Store) removeMarkdown(id int64) {
	if !s.markdown {
		return
	}
	matches, _ := filepath.Glob(filepath.Join(s.dir, "markdown", "*", fmt.Sprintf("%06d-*.md", id)))
	for _, p := range matches {
		os.Remove(p)
	}
}

func (s *Store) ExportCold(outDir string, since int64) (string, error) {
	os.MkdirAll(outDir, 0o750)
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		return "", err
	}
	defer enc.Close()
	var buf strings.Builder
	rows, err := s.db.Query(`select id, kind, tier, title, tags, body, created_at from memories where created_at>=?`, since)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var id, created int64
		var kind, tier, title, tags, body string
		if err := rows.Scan(&id, &kind, &tier, &title, &tags, &body, &created); err != nil {
			return "", err
		}
		line, _ := json.Marshal(Mem{ID: id, Kind: kind, Tier: tier, Title: title, Body: body,
			Tags: splitTags(tags), CreatedAt: created})
		buf.Write(line)
		buf.WriteByte('\n')
	}
	name := filepath.Join(outDir, time.Now().Format("2006-01-02")+".jsonl.zst")
	if err := os.WriteFile(name, enc.EncodeAll([]byte(buf.String()), nil), 0o640); err != nil {
		return "", err
	}
	return name, rows.Err()
}

// cleanTags trims, de-duplicates and space-joins tags so the stored string is
// also a usable exact-match haystack.
func cleanTags(tags []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		t = strings.Join(strings.Fields(t), "_")
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

func splitTags(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Fields(strings.ReplaceAll(s, "_", " "))
}

// tagToken normalises a filter tag the same way cleanTags normalises a stored
// one, so the padded-token probe lines up.
func tagToken(t string) string {
	return strings.Join(strings.Fields(t), "_")
}

func likeEscape(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// tagHits counts the query terms that the row's tags cover. Tags are the
// caller's own mnemonics, so a hit there is a stronger signal than the same
// word appearing somewhere in the body. Latin tags match as whole tokens; CJK
// tags match as substrings because a tag such as 对象存储 should answer 存储.
func tagHits(terms, tags []string) int {
	if len(terms) == 0 || len(tags) == 0 {
		return 0
	}
	set := make(map[string]bool, len(tags)*2)
	for _, tag := range tags {
		for _, tok := range strings.Fields(strings.ToLower(tag)) {
			set[tok] = true
		}
	}
	n := 0
	for _, t := range terms {
		t = strings.ToLower(t)
		if t == "" {
			continue
		}
		if set[t] {
			n++
			continue
		}
		if isCJK([]rune(t)[0]) {
			for tag := range set {
				if strings.Contains(tag, t) {
					n++
					break
				}
			}
		}
	}
	return n
}

// bodyLimit is deliberately tight: the value of a memory is in being short
// enough to inject, not in completeness.
func bodyLimit(kind string) int {
	switch kind {
	case "event":
		return 600
	case "proc":
		return 1200
	case "pref":
		return 400
	}
	return 800
}

func validKind(k string) bool {
	switch k {
	case "pref", "fact", "event", "task", "proc":
		return true
	}
	return false
}

func defaultTier(kind string) string {
	switch kind {
	case "pref":
		return "core"
	case "event":
		return "short"
	case "task":
		return "short"
	}
	return "long"
}

func defaultExpiry(tier string, ts int64) int64 {
	switch tier {
	case "ephemeral":
		return ts + 7*86400
	case "short":
		return ts + 60*86400
	}
	return 0
}

func halfLife(tier string) float64 {
	switch tier {
	case "core":
		return 3650
	case "long":
		return 365
	case "short":
		return 30
	}
	return 3
}

func defaultStr(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func defaultInt(a, b int) int {
	if a > 0 {
		return a
	}
	return b
}

func clampInt(v, lo, hi int) int {
	if v == 0 {
		return 3
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func minFloat(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

func exp(x float64) float64 { return math.Exp(x) }

func preview(title, body string, n int) string {
	s := strings.TrimSpace(body)
	if title != "" {
		s = title + " — " + s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func slug(title, body string) string {
	src := defaultStr(title, body)
	var b strings.Builder
	for _, r := range src {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + 32)
		case isCJK(r):
			b.WriteRune(r)
		case r == '-' || r == '_':
			b.WriteRune('-')
		default:
			b.WriteByte('-')
		}
		if b.Len() >= 40 {
			break
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "mem"
	}
	return out
}

func fmtTime(ts int64) string {
	if ts == 0 {
		return ""
	}
	return time.Unix(ts, 0).Format(time.RFC3339)
}

// parseTimeOr accepts unix seconds, RFC3339, "YYYY-MM-DD", relative "-7d"/"24h",
// or keywords "now". Zero and nil fall back to def.
func parseTimeOr(v any, def int64) int64 {
	switch t := v.(type) {
	case nil:
		return def
	case int64:
		return t
	case int:
		return int64(t)
	case float64:
		return int64(t)
	case json.Number:
		n, err := t.Int64()
		if err == nil {
			return n
		}
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return def
		}
		if s == "now" {
			return now()
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n
		}
		if ts, err := time.Parse(time.RFC3339, s); err == nil {
			return ts.Unix()
		}
		if ts, err := time.ParseInLocation("2006-01-02 15:04", s, time.Local); err == nil {
			return ts.Unix()
		}
		if ts, err := time.ParseInLocation("2006-01-02", s, time.Local); err == nil {
			return ts.Unix()
		}
		d, err := parseRelDuration(s)
		if err == nil {
			return now() + int64(d.Seconds())
		}
	}
	return def
}

// parseRelDuration accepts Go durations plus day/week units, so callers can
// write "-30d" or "-2w" without remembering that time.ParseDuration lacks them.
func parseRelDuration(s string) (time.Duration, error) {
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	} else if strings.HasPrefix(s, "+") {
		s = s[1:]
	}
	var d time.Duration
	if n, err := strconv.Atoi(s); err == nil {
		d = time.Duration(n) * time.Second
	} else if strings.HasSuffix(s, "d") {
		n, err := strconv.Atoi(strings.TrimSuffix(s, "d"))
		if err != nil {
			return 0, err
		}
		d = time.Duration(n) * 24 * time.Hour
	} else if strings.HasSuffix(s, "w") {
		n, err := strconv.Atoi(strings.TrimSuffix(s, "w"))
		if err != nil {
			return 0, err
		}
		d = time.Duration(n) * 7 * 24 * time.Hour
	} else {
		var err error
		d, err = time.ParseDuration(s)
		if err != nil {
			return 0, err
		}
	}
	if neg {
		d = -d
	}
	return d, nil
}
