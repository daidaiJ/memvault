//go:build gse

package main

import (
	"fmt"
	"os"

	"github.com/go-ego/gse"
)

var gseDict = envOr("GSE_DICT", "zh_s")

func init() {
	registerTokenizer("gse", func(variant string) (Tokenizer, error) {
		seg, err := gse.NewEmbed(gseDict)
		if err != nil {
			return nil, fmt.Errorf("gse dictionary %q: %w", gseDict, err)
		}
		base, err := newWordTokenizer("gse", variant, func(s string) []string {
			return seg.Cut(s, true)
		})
		if err != nil {
			return nil, err
		}
		return base, nil
	})
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
