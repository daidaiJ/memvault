package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"time"
)

type tokenizeResult struct {
	Docs       int     `json:"docs"`
	Repeat     int     `json:"repeat"`
	MS         float64 `json:"ms"`
	DocsPerSec float64 `json:"docs_per_sec"`
	MBPerSec   float64 `json:"mb_per_sec"`
	NSDoc      float64 `json:"ns_per_doc"`
	TokensDoc  float64 `json:"tokens_per_doc"`
	MallocsDoc float64 `json:"mallocs_per_doc"`
}

type memoryResult struct {
	HeapAfterInitMB float64 `json:"heap_after_init_mb"`
	HeapAfterEvalMB float64 `json:"heap_after_eval_mb"`
	RSSAfterEvalMB  float64 `json:"rss_after_eval_mb"`
}

type result struct {
	Route       string         `json:"route"`
	Variant     string         `json:"variant"`
	Dataset     string         `json:"dataset,omitempty"`
	GOOS        string         `json:"goos"`
	GOARCH      string         `json:"goarch"`
	GoVersion   string         `json:"go_version"`
	CGOEnabled  bool           `json:"cgo_enabled"`
	InitMS      float64        `json:"init_ms"`
	BinaryBytes int64          `json:"binary_bytes"`
	Docs        int            `json:"docs"`
	Queries     int            `json:"queries"`
	Tokenize    tokenizeResult `json:"tokenize"`
	CallNS      float64        `json:"call_ns,omitempty"`
	Index       indexResult    `json:"index"`
	Memory      memoryResult   `json:"memory"`
	Sample      map[string]any `json:"sample,omitempty"`
}

func main() {
	route := flag.String("route", "baseline", "tokenizer route: baseline, gse, jieba-cgo, jieba-purego")
	variant := flag.String("variant", "dual", "words or dual (CJK bigrams added)")
	docs := flag.Int("docs", len(baseDocs), "number of documents; values above the base corpus create numbered copies")
	dataset := flag.String("dataset", "", "directory with corpus.jsonl and queries.jsonl (overrides the synthetic corpus)")
	docLimit := flag.Int("doclimit", 0, "dataset mode: max documents, 0 = all")
	queryLimit := flag.Int("qlimit", 0, "dataset mode: max queries, 0 = all")
	repeat := flag.Int("repeat", 10, "tokenisation benchmark repetitions")
	iters := flag.Int("iters", 20, "search iterations per query")
	keepDB := flag.Bool("keep-db", false, "keep the temporary SQLite database")
	lib := flag.String("lib", "", "path to the jieba shared library (overrides MV_JIEBA_LIB)")
	qmode := flag.String("qmode", "plain", "query mode: plain, stop, idf, idfstop")
	dumpRanks := flag.String("dump-ranks", "", "write top-50 ranked IDs per query to this JSONL file")
	maxDF := flag.Float64("maxdf", 0, "drop query terms present in more than this fraction of docs (0 = off)")
	qplan := flag.String("qplan", "or", "query plan: or, and")
	cpuProfile := flag.String("cpuprofile", "", "write a CPU profile of the query phase to this file")
	callBench := flag.Bool("callbench", false, "measure the FFI layer with repeated mv_init calls")
	list := flag.Bool("list", false, "list compiled-in routes")
	sample := flag.Bool("sample", false, "print sample tokens for one mixed sentence")
	flag.Parse()

	if *list {
		fmt.Println(strings.Join(routeNames(), "\n"))
		return
	}
	jiebaLibFlag = *lib
	if *repeat < 1 {
		*repeat = 1
	}
	if *iters < 1 {
		*iters = 1
	}

	start := time.Now()
	tok, err := newTokenizer(*route, *variant)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(2)
	}
	if err := tok.Init(); err != nil {
		fmt.Fprintln(os.Stderr, "init:", err)
		os.Exit(2)
	}
	initMS := float64(time.Since(start).Microseconds()) / 1000

	var allDocs []testDoc
	var queries []testQuery
	if *dataset != "" {
		allDocs, queries, err = loadDataset(*dataset, *docLimit, *queryLimit)
		if err != nil {
			fmt.Fprintln(os.Stderr, "dataset:", err)
			os.Exit(2)
		}
	} else {
		allDocs = buildDocs(*docs)
		queries = buildQueries(allDocs)
	}
	if *sample {
		text := "Qwen3-Embedding 部署与 C++ 扩展，CI/CD 流水线"
		t := tok.Tokenize(text)
		fmt.Fprintf(os.Stderr, "sample words: %v\ngrams: %v\n", t.Words, t.Grams)
	}

	heapInit := readHeapMB()
	var callNS float64
	if *callBench {
		if ping := callPings[tok.Name()]; ping != nil {
			const n = 200000
			for i := 0; i < 1000; i++ {
				ping()
			}
			t0 := time.Now()
			for i := 0; i < n; i++ {
				ping()
			}
			callNS = round2(float64(time.Since(t0).Nanoseconds()) / n)
		}
	}
	tokRes := benchTokenize(tok, allDocs, *repeat)
	queryProfilePath = *cpuProfile
	idxRes, err := runEval(tok, allDocs, queries, *iters, *keepDB, *qmode, *dumpRanks, *maxDF, *qplan)
	if err != nil {
		fmt.Fprintln(os.Stderr, "eval:", err)
		os.Exit(1)
	}
	heapEnd := readHeapMB()

	exe, _ := os.Executable()
	var binBytes int64
	if st, err := os.Stat(exe); err == nil {
		binBytes = st.Size()
	}
	out := result{
		Route:       tok.Name(),
		Variant:     *variant,
		Dataset:     *dataset,
		GOOS:        runtime.GOOS,
		GOARCH:      runtime.GOARCH,
		GoVersion:   runtime.Version(),
		CGOEnabled:  cgoEnabled(),
		InitMS:      round2(initMS),
		BinaryBytes: binBytes,
		Docs:        len(allDocs),
		Queries:     len(queries),
		Tokenize:    tokRes,
		CallNS:      callNS,
		Index:       idxRes,
		Memory: memoryResult{
			HeapAfterInitMB: round2(heapInit),
			HeapAfterEvalMB: round2(heapEnd),
			RSSAfterEvalMB:  round2(readRSSMB()),
		},
	}
	if *sample {
		t := tok.Tokenize("Qwen3-Embedding 部署与 C++ 扩展，CI/CD 流水线")
		out.Sample = map[string]any{"words": t.Words, "grams": t.Grams}
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(b))
}

func benchTokenize(tok Tokenizer, docs []testDoc, repeat int) tokenizeResult {
	texts := make([]string, len(docs))
	var bytes int64
	for i, d := range docs {
		texts[i] = d.Title + " " + d.Body + " " + strings.Join(d.Tags, " ")
		bytes += int64(len(texts[i]))
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	start := time.Now()
	var tokenCount int64
	for r := 0; r < repeat; r++ {
		for _, text := range texts {
			t := tok.Tokenize(text)
			tokenCount += int64(len(t.Words) + len(t.Grams))
		}
	}
	dur := time.Since(start)
	if dur <= 0 {
		dur = time.Nanosecond
	}
	runtime.ReadMemStats(&after)
	calls := float64(len(texts) * repeat)
	sec := dur.Seconds()
	return tokenizeResult{
		Docs:       len(texts),
		Repeat:     repeat,
		MS:         round2(float64(dur.Microseconds()) / 1000),
		DocsPerSec: round2(calls / sec),
		MBPerSec:   round2(float64(bytes) * float64(repeat) / 1048576 / sec),
		NSDoc:      round2(float64(dur.Nanoseconds()) / calls),
		TokensDoc:  round2(float64(tokenCount) / calls),
		MallocsDoc: round2(float64(after.Mallocs-before.Mallocs) / calls),
	}
}

func readHeapMB() float64 {
	var ms runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms)
	return float64(ms.HeapAlloc) / 1048576
}

func readRSSMB() float64 {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			var kb float64
			fmt.Sscanf(strings.TrimSpace(strings.TrimPrefix(line, "VmRSS:")), "%f", &kb)
			return kb / 1024
		}
	}
	return 0
}

func cgoEnabled() bool {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, s := range bi.Settings {
		if s.Key == "CGO_ENABLED" {
			return s.Value == "1"
		}
	}
	return false
}

func round2(f float64) float64 {
	return float64(int64(f*100+0.5)) / 100
}

func round4(f float64) float64 {
	return float64(int64(f*10000+0.5)) / 10000
}

func pct(ts []float64, p float64) float64 {
	if len(ts) == 0 {
		return 0
	}
	i := int(float64(len(ts)) * p)
	if i >= len(ts) {
		i = len(ts) - 1
	}
	return ts[i]
}

func sum(ts []float64) float64 {
	var total float64
	for _, v := range ts {
		total += v
	}
	return total
}
