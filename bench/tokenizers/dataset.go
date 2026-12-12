package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"unicode"
)

// datasetDoc and datasetQuery mirror the JSONL files produced by the
// t2convert helper (or any corpus with the same shape).
type datasetDoc struct {
	ID    int      `json:"id"`
	Title string   `json:"title"`
	Body  string   `json:"body"`
	Tags  []string `json:"tags"`
}

type datasetQuery struct {
	ID     int    `json:"id"`
	Text   string `json:"text"`
	Labels []int  `json:"labels"`
}

func loadDataset(dir string, docLimit, queryLimit int) ([]testDoc, []testQuery, error) {
	docs, err := readDatasetDocs(filepath.Join(dir, "corpus.jsonl"))
	if err != nil {
		return nil, nil, err
	}
	queries, err := readDatasetQueries(filepath.Join(dir, "queries.jsonl"))
	if err != nil {
		return nil, nil, err
	}

	if docLimit > 0 && docLimit < len(docs) {
		docs, queries = subsampleDocs(docs, queries, docLimit)
	}
	if queryLimit > 0 && queryLimit < len(queries) {
		queries = subsampleQueries(queries, queryLimit)
	}
	for i := range queries {
		queries[i].Shape = queryShape(queries[i].Text)
	}
	if len(docs) == 0 || len(queries) == 0 {
		return nil, nil, fmt.Errorf("dataset %s has %d docs and %d queries", dir, len(docs), len(queries))
	}
	return docs, queries, nil
}

func readDatasetDocs(path string) ([]testDoc, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	var out []testDoc
	for {
		var d datasetDoc
		if err := dec.Decode(&d); err == io.EOF {
			break
		} else if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		out = append(out, testDoc{ID: d.ID, Title: d.Title, Body: d.Body, Tags: d.Tags})
	}
	return out, nil
}

func readDatasetQueries(path string) ([]testQuery, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	var out []testQuery
	for {
		var q datasetQuery
		if err := dec.Decode(&q); err == io.EOF {
			break
		} else if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		out = append(out, testQuery{Text: q.Text, Labels: q.Labels})
	}
	return out, nil
}

// subsampleDocs keeps an even stride across the corpus and remaps document
// IDs, dropping queries whose positives all fell outside the sample.
func subsampleDocs(docs []testDoc, queries []testQuery, limit int) ([]testDoc, []testQuery) {
	step := float64(len(docs)) / float64(limit)
	picked := make([]testDoc, 0, limit)
	idmap := make(map[int]int, limit)
	for i := 0; i < limit; i++ {
		d := docs[int(float64(i)*step)]
		old := d.ID
		d.ID = i + 1
		idmap[old] = d.ID
		picked = append(picked, d)
	}

	out := queries[:0]
	for _, q := range queries {
		labels := make([]int, 0, len(q.Labels))
		for _, id := range q.Labels {
			if mapped, ok := idmap[id]; ok {
				labels = append(labels, mapped)
			}
		}
		if len(labels) == 0 {
			continue
		}
		q.Labels = labels
		out = append(out, q)
	}
	return picked, out
}

func subsampleQueries(queries []testQuery, limit int) []testQuery {
	step := float64(len(queries)) / float64(limit)
	out := make([]testQuery, 0, limit)
	for i := 0; i < limit; i++ {
		out = append(out, queries[int(float64(i)*step)])
	}
	return out
}

// queryShape buckets by length so the report can show whether dictionary
// segmentation helps long natural-language queries, which is the hypothesis.
func queryShape(text string) string {
	runes := []rune(text)
	mixed := false
	for _, r := range runes {
		if r < 128 && unicode.IsLetter(r) {
			mixed = true
			break
		}
	}
	var bucket string
	switch {
	case len(runes) <= 6:
		bucket = "short"
	case len(runes) <= 12:
		bucket = "medium"
	default:
		bucket = "long"
	}
	if mixed {
		return "mixed-" + bucket
	}
	return bucket
}
