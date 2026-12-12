package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/parquet-go/parquet-go"
)

type corpusRow struct {
	ID    string `parquet:"_id"`
	Text  string `parquet:"text"`
	Title string `parquet:"title"`
}

type queryRow struct {
	ID   string `parquet:"_id"`
	Text string `parquet:"text"`
}

type qrelRow struct {
	QueryID  string `parquet:"query-id"`
	CorpusID string `parquet:"corpus-id"`
	Score    int    `parquet:"score"`
}

type outDoc struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
	Body  string `json:"body"`
}

type outQuery struct {
	ID     int    `json:"id"`
	Text   string `json:"text"`
	Labels []int  `json:"labels"`
}

func readRows[T any](path string) ([]T, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	pf, err := parquet.OpenFile(f, st.Size())
	if err != nil {
		return nil, err
	}
	r := parquet.NewGenericReader[T](pf)
	defer r.Close()
	out := make([]T, 0, int(pf.NumRows()))
	buf := make([]T, 1024)
	for {
		n, err := r.Read(buf)
		out = append(out, buf[:n]...)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if n == 0 {
			break
		}
	}
	return out, nil
}

func main() {
	raw := flag.String("raw", "raw", "directory with corpus/queries/qrels parquet files")
	out := flag.String("out", "data", "output directory")
	flag.Parse()

	corpusPath := filepath.Join(*raw, "corpus_dev-00000-of-00001.parquet")
	queriesPath := filepath.Join(*raw, "queries_dev-00000-of-00001.parquet")
	qrelsPath := filepath.Join(*raw, "data_dev-00000-of-00001.parquet")

	corpus, err := readRows[corpusRow](corpusPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "corpus:", err)
		os.Exit(1)
	}
	qrels, err := readRows[qrelRow](qrelsPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "qrels:", err)
		os.Exit(1)
	}
	queries, err := readRows[queryRow](queriesPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "queries:", err)
		os.Exit(1)
	}

	if err := os.MkdirAll(*out, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	corpusID := make(map[string]int, len(corpus))
	f, err := os.Create(filepath.Join(*out, "corpus.jsonl"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	bw := bufio.NewWriter(f)
	enc := json.NewEncoder(bw)
	for i, d := range corpus {
		id := i + 1
		corpusID[d.ID] = id
		if err := enc.Encode(outDoc{ID: id, Title: d.Title, Body: d.Text}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	if err := bw.Flush(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	f.Close()

	labels := make(map[string][]int)
	for _, q := range qrels {
		if q.Score <= 0 {
			continue
		}
		if id, ok := corpusID[q.CorpusID]; ok {
			labels[q.QueryID] = append(labels[q.QueryID], id)
		}
	}

	f, err = os.Create(filepath.Join(*out, "queries.jsonl"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	bw = bufio.NewWriter(f)
	enc = json.NewEncoder(bw)
	written := 0
	totalLabels := 0
	for _, q := range queries {
		ids := labels[q.ID]
		if len(ids) == 0 {
			continue
		}
		sort.Ints(ids)
		if err := enc.Encode(outQuery{ID: written + 1, Text: q.Text, Labels: ids}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		written++
		totalLabels += len(ids)
	}
	if err := bw.Flush(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	f.Close()

	fmt.Printf("corpus=%d queries=%d with_labels=%d labels=%d avg_labels=%.2f\n",
		len(corpus), len(queries), written, totalLabels, float64(totalLabels)/float64(written))
}
