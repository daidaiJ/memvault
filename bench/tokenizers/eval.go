package main

import (
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime/pprof"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type quality struct {
	Queries int                `json:"queries"`
	Recall  float64            `json:"recall10"`
	MRR     float64            `json:"mrr10"`
	NDCG    float64            `json:"ndcg10"`
	Top1    float64            `json:"top1"`
	ByShape map[string]quality `json:"by_shape,omitempty"`
}

type vocabStats struct {
	Terms              int   `json:"terms"`
	RawVocabBytes      int64 `json:"raw_vocab_bytes"`
	IDVocabBytes       int64 `json:"id_vocab_bytes"`
	RawStreamBytes     int64 `json:"raw_stream_bytes"`
	EncodedStreamBytes int64 `json:"encoded_stream_bytes"`
}

type indexResult struct {
	Docs        int        `json:"docs"`
	QueryMode   string     `json:"query_mode"`
	Vocab       vocabStats `json:"vocab"`
	IndexMS     float64    `json:"index_ms"`
	DocsPerSec  float64    `json:"docs_per_sec"`
	DBBytes     int64      `json:"db_bytes"`
	SearchP50MS float64    `json:"search_p50_ms"`
	SearchP95MS float64    `json:"search_p95_ms"`
	SearchP99MS float64    `json:"search_p99_ms"`
	SearchRPS   float64    `json:"search_rps"`
	Quality     quality    `json:"quality"`
}

func runEval(tok Tokenizer, docs []testDoc, queries []testQuery, iters int, keepDB bool, qmode, ranksPath string, maxDF float64, qplan string) (indexResult, error) {
	tmp, err := os.MkdirTemp("", "mvtok-")
	if err != nil {
		return indexResult{}, err
	}
	if !keepDB {
		defer os.RemoveAll(tmp)
	}
	path := filepath.Join(tmp, "bench.db")
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)" +
		"&_pragma=synchronous(NORMAL)&_pragma=cache_size(-65536)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return indexResult{}, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	if _, err := db.Exec(`create virtual table docs using fts5(
		title, body, grams,
		tokenize='unicode61 remove_diacritics 2'
	)`); err != nil {
		return indexResult{}, err
	}

	df := make(map[string]int)
	vocab := make(map[string]uint32)
	var vstats vocabStats
	start := time.Now()
	tx, err := db.Begin()
	if err != nil {
		return indexResult{}, err
	}
	stmt, err := tx.Prepare(`insert into docs(rowid,title,body,grams) values(?,?,?,?)`)
	if err != nil {
		return indexResult{}, err
	}
	for i, d := range docs {
		tt := tok.Tokenize(d.Title)
		bt := tok.Tokenize(d.Body + " " + strings.Join(d.Tags, " "))
		titleTokens := append(append([]string{}, tt.Words...), tt.Grams...)
		bodyTokens := append(append([]string{}, bt.Words...), bt.Grams...)
		grams := append(append([]string{}, tt.Grams...), bt.Grams...)
		seen := make(map[string]struct{}, len(titleTokens)+len(bodyTokens))
		for _, s := range titleTokens {
			seen[s] = struct{}{}
		}
		for _, s := range bodyTokens {
			seen[s] = struct{}{}
		}
		for s := range seen {
			df[s]++
		}
		for _, s := range append(append([]string{}, titleTokens...), bodyTokens...) {
			id, ok := vocab[s]
			if !ok {
				id = uint32(len(vocab) + 1)
				vocab[s] = id
				vstats.RawVocabBytes += int64(len(s) + 1)
				vstats.IDVocabBytes += int64(len(strconv.FormatUint(uint64(id), 36)) + 1)
			}
			vstats.RawStreamBytes += int64(len(s) + 1)
			var buf [binary.MaxVarintLen64]byte
			vstats.EncodedStreamBytes += int64(binary.PutUvarint(buf[:], uint64(id)))
		}
		if _, err := stmt.Exec(d.ID, strings.Join(titleTokens, " "), strings.Join(bodyTokens, " "), strings.Join(grams, " ")); err != nil {
			return indexResult{}, fmt.Errorf("insert doc %d: %w", d.ID, err)
		}
		if (i+1)%500 == 0 {
			if err := stmt.Close(); err != nil {
				return indexResult{}, err
			}
			if err := tx.Commit(); err != nil {
				return indexResult{}, err
			}
			tx, err = db.Begin()
			if err != nil {
				return indexResult{}, err
			}
			stmt, err = tx.Prepare(`insert into docs(rowid,title,body,grams) values(?,?,?,?)`)
			if err != nil {
				return indexResult{}, err
			}
		}
	}
	if err := stmt.Close(); err != nil {
		return indexResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return indexResult{}, err
	}
	indexMS := float64(time.Since(start).Microseconds()) / 1000

	if _, err := db.Exec(`insert into docs(docs) values('optimize')`); err != nil {
		return indexResult{}, err
	}
	if _, err := db.Exec(`pragma wal_checkpoint(truncate)`); err != nil {
		return indexResult{}, err
	}
	if _, err := db.Exec(`vacuum`); err != nil {
		return indexResult{}, err
	}
	var pageCount, pageSize int64
	db.QueryRow(`pragma page_count`).Scan(&pageCount)
	db.QueryRow(`pragma page_size`).Scan(&pageSize)

	// Warm page cache and statement cache with one pass, then measure.
	useIDF := qmode == "idf" || qmode == "idfstop"
	dropStop := qmode == "stop" || qmode == "idfstop"
	type queryPlan struct {
		testQuery
		match   string
		weights map[string]float64
		total   float64
	}
	plans := make([]queryPlan, 0, len(queries))
	for _, q := range queries {
		t := tok.Tokenize(q.Text)
		if dropStop {
			t = filterStop(t)
			if len(t.Words)+len(t.Grams) == 0 {
				t = tok.Tokenize(q.Text)
			}
		}
		if maxDF > 0 {
			t = filterHighDF(t, df, len(docs), maxDF)
		}
		m := matchExpr(t, qplan)
		if m == "" {
			continue
		}
		weights, total := idfWeights(t, df, len(docs))
		plans = append(plans, queryPlan{testQuery: q, match: m, weights: weights, total: total})
		if useIDF {
			if _, err := searchCandidates(db, m, 50); err != nil {
				return indexResult{}, fmt.Errorf("search %q: %w", q.Text, err)
			}
		} else if _, err := searchIDs(db, m, 10); err != nil {
			return indexResult{}, fmt.Errorf("search %q: %w", q.Text, err)
		}
	}
	if len(plans) == 0 {
		return indexResult{}, fmt.Errorf("no usable queries")
	}

	if queryProfilePath != "" {
		pf, err := os.Create(queryProfilePath)
		if err != nil {
			return indexResult{}, err
		}
		if err := pprof.StartCPUProfile(pf); err != nil {
			pf.Close()
			return indexResult{}, err
		}
		defer func() {
			pprof.StopCPUProfile()
			pf.Close()
		}()
	}

	limit := 10
	if ranksPath != "" {
		limit = 50
	}
	var lat []float64
	results := make([][]int, len(plans))
	for qi, p := range plans {
		for i := 0; i < iters; i++ {
			t0 := time.Now()
			var ids []int
			var err error
			if useIDF {
				var cands []candidate
				cands, err = searchCandidates(db, p.match, 50)
				if err == nil {
					ids = rerankIDF(cands, p.weights, p.total, limit)
				}
			} else {
				ids, err = searchIDs(db, p.match, limit)
			}
			if err != nil {
				return indexResult{}, fmt.Errorf("search %q: %w", p.Text, err)
			}
			lat = append(lat, float64(time.Since(t0).Microseconds())/1000)
			if i == 0 {
				results[qi] = ids
			}
		}
	}
	if ranksPath != "" {
		f, err := os.Create(ranksPath)
		if err != nil {
			return indexResult{}, err
		}
		enc := json.NewEncoder(f)
		for i, ids := range results {
			line := rankLine{Q: i, Text: plans[i].Text, Labels: plans[i].Labels, IDs: ids}
			if err := enc.Encode(line); err != nil {
				f.Close()
				return indexResult{}, err
			}
		}
		if err := f.Close(); err != nil {
			return indexResult{}, err
		}
	}
	sort.Float64s(lat)
	q := quality{Queries: len(plans), ByShape: map[string]quality{}}
	shapeAgg := map[string]*quality{}
	for i, p := range plans {
		rel := make(map[int]bool, len(p.Labels))
		for _, id := range p.Labels {
			rel[id] = true
		}
		r, mrr, ndcg, top1 := score(results[i], rel)
		q.Recall += r
		q.MRR += mrr
		q.NDCG += ndcg
		q.Top1 += top1
		s := shapeAgg[p.Shape]
		if s == nil {
			s = &quality{ByShape: map[string]quality{}}
			shapeAgg[p.Shape] = s
		}
		s.Queries++
		s.Recall += r
		s.MRR += mrr
		s.NDCG += ndcg
		s.Top1 += top1
	}
	finalizeQuality(&q)
	for shape, s := range shapeAgg {
		finalizeQuality(s)
		q.ByShape[shape] = *s
	}
	vstats.Terms = len(vocab)
	return indexResult{
		Docs:        len(docs),
		QueryMode:   qmode,
		Vocab:       vstats,
		IndexMS:     round2(indexMS),
		DocsPerSec:  round2(float64(len(docs)) / (indexMS / 1000)),
		DBBytes:     pageCount * pageSize,
		SearchP50MS: round2(pct(lat, 0.50)),
		SearchP95MS: round2(pct(lat, 0.95)),
		SearchP99MS: round2(pct(lat, 0.99)),
		SearchRPS:   round2(float64(len(lat)) / (sum(lat) / 1000)),
		Quality:     q,
	}, nil
}

var queryProfilePath string

type rankLine struct {
	Q      int    `json:"q"`
	Text   string `json:"text"`
	Labels []int  `json:"labels"`
	IDs    []int  `json:"ids"`
}

func searchIDs(db *sql.DB, match string, limit int) ([]int, error) {
	rows, err := db.Query(`select rowid, bm25(docs, 3.0, 1.0, 0.3) as rank
		from docs where docs match ? order by rank limit ?`, match, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var id int
		var rank float64
		if err := rows.Scan(&id, &rank); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

type candidate struct {
	id     int
	rank   float64
	tokens map[string]struct{}
}

func searchCandidates(db *sql.DB, match string, limit int) ([]candidate, error) {
	rows, err := db.Query(`select rowid, bm25(docs, 3.0, 1.0, 0.3) as rank, title, body, grams
		from docs where docs match ? order by rank limit ?`, match, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []candidate
	for rows.Next() {
		var c candidate
		var title, body, grams string
		if err := rows.Scan(&c.id, &c.rank, &title, &body, &grams); err != nil {
			return nil, err
		}
		c.tokens = make(map[string]struct{})
		for _, s := range strings.Fields(title + " " + body + " " + grams) {
			c.tokens[s] = struct{}{}
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func rerankIDF(cands []candidate, weights map[string]float64, total float64, limit int) []int {
	if len(cands) == 0 {
		return nil
	}
	minRank, maxRank := cands[0].rank, cands[0].rank
	for _, c := range cands {
		if c.rank < minRank {
			minRank = c.rank
		}
		if c.rank > maxRank {
			maxRank = c.rank
		}
	}
	type scored struct {
		id    int
		score float64
		rank  float64
	}
	list := make([]scored, 0, len(cands))
	for _, c := range cands {
		norm := 0.0
		if maxRank > minRank {
			norm = (maxRank - c.rank) / (maxRank - minRank)
		}
		cov := 0.0
		if total > 0 {
			var hit float64
			for tok, w := range weights {
				if _, ok := c.tokens[tok]; ok {
					hit += w
				}
			}
			cov = hit / total
		}
		list = append(list, scored{id: c.id, score: 0.65*norm + 0.35*cov, rank: c.rank})
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].score != list[j].score {
			return list[i].score > list[j].score
		}
		return list[i].rank < list[j].rank
	})
	if len(list) > limit {
		list = list[:limit]
	}
	out := make([]int, len(list))
	for i, s := range list {
		out[i] = s.id
	}
	return out
}

func idfWeights(t Tokens, df map[string]int, n int) (map[string]float64, float64) {
	terms := dedup(append(append([]string{}, t.Words...), t.Grams...))
	out := make(map[string]float64, len(terms))
	var total float64
	for _, term := range terms {
		w := math.Log(float64(n+1)/float64(df[term]+1)) + 1
		out[term] = w
		total += w
	}
	return out, total
}

func filterStop(t Tokens) Tokens {
	out := Tokens{}
	for _, w := range t.Words {
		if !stopwords[w] {
			out.Words = append(out.Words, w)
		}
	}
	for _, g := range t.Grams {
		if !stopwords[g] {
			out.Grams = append(out.Grams, g)
		}
	}
	return out
}

// filterHighDF drops terms that appear in more than maxDF of the corpus.
// Function words otherwise dominate the OR plan and inflate both the
// candidate set and query latency.
func filterHighDF(t Tokens, df map[string]int, n int, maxDF float64) Tokens {
	limit := int(maxDF * float64(n))
	out := Tokens{}
	for _, w := range t.Words {
		if df[w] <= limit {
			out.Words = append(out.Words, w)
		}
	}
	for _, g := range t.Grams {
		if df[g] <= limit {
			out.Grams = append(out.Grams, g)
		}
	}
	if len(out.Words)+len(out.Grams) == 0 {
		return t
	}
	return out
}

var stopwords = map[string]bool{
	"的": true, "了": true, "在": true, "与": true, "和": true, "及": true,
	"中": true, "是": true, "有": true, "这": true, "那": true, "就": true,
	"也": true, "很": true, "都": true, "而": true, "被": true, "把": true,
	"让": true, "从": true, "到": true, "对": true, "为": true, "以": true,
	"或": true, "等": true, "怎么": true, "如何": true, "什么": true,
	"为什么": true, "哪些": true, "一个": true, "这个": true, "那个": true,
}

// matchExpr ORs every query token across the title/words columns and the
// bigram fallback column. The point is to compare tokenisers under one fixed
// query plan, not to reproduce every P0 ranking nuance.
func matchExpr(t Tokens, qplan string) string {
	var clauses []string
	for _, w := range dedup(t.Words) {
		w = ftsQuote(w)
		clauses = append(clauses, `(title:`+w+` OR body:`+w+`)`)
	}
	for _, g := range dedup(t.Grams) {
		g = ftsQuote(g)
		clauses = append(clauses, `grams:`+g)
	}
	sep := " OR "
	if qplan == "and" {
		sep = " AND "
	}
	return strings.Join(clauses, sep)
}

func ftsQuote(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func score(ids []int, rel map[int]bool) (recall, mrr, ndcg, top1 float64) {
	if len(rel) == 0 {
		return 0, 0, 0, 0
	}
	hits := 0
	first := 0
	for i, id := range ids {
		if rel[id] {
			hits++
			if first == 0 {
				first = i + 1
			}
		}
	}
	denom := len(rel)
	if denom > 10 {
		denom = 10
	}
	recall = float64(hits) / float64(denom)
	if recall > 1 {
		recall = 1
	}
	if first > 0 {
		mrr = 1 / float64(first)
		top1 = 0
		if first == 1 {
			top1 = 1
		}
	}
	var dcg, idcg float64
	for i, id := range ids {
		if i >= 10 {
			break
		}
		if rel[id] {
			dcg += 1 / math.Log2(float64(i+2))
		}
	}
	for i := 0; i < denom; i++ {
		idcg += 1 / math.Log2(float64(i+2))
	}
	if idcg > 0 {
		ndcg = dcg / idcg
	}
	return recall, mrr, ndcg, top1
}

func finalizeQuality(q *quality) {
	if q.Queries == 0 {
		return
	}
	n := float64(q.Queries)
	q.Recall = round4(q.Recall / n)
	q.MRR = round4(q.MRR / n)
	q.NDCG = round4(q.NDCG / n)
	q.Top1 = round4(q.Top1 / n)
}
