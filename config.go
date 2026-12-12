package main

import (
	"fmt"
	"os"
	"strconv"
)

// rankWeights holds the FTS5 BM25 column weights. The defaults match the
// weights used since v0.1.0; deployments can override them per host.
type rankWeights struct {
	title float64
	body  float64
	tags  float64
	grams float64
}

func envFloat(name string, def float64) float64 {
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v < 0 {
		return def
	}
	return v
}

var ftsWeights = rankWeights{
	title: envFloat("MV_BM25_TITLE", 3.0),
	body:  envFloat("MV_BM25_BODY", 1.0),
	tags:  envFloat("MV_BM25_TAGS", 10.0),
	grams: envFloat("MV_BM25_GRAMS", 0.5),
}

func (w rankWeights) expr() string {
	return fmt.Sprintf("bm25(mem_fts, %g, %g, %g, %g)", w.title, w.body, w.tags, w.grams)
}
