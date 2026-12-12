package main

import "strings"

// wordTokenizer wraps a dictionary segmenter. Only CJK runs are passed to the
// segmenter; Latin identifiers keep the shared normalisation and expansion so
// every route gets the same technical-token handling.
type wordTokenizer struct {
	name         string
	dual         bool
	gramsPerWord bool
	cut          func(string) []string
	inited       bool
}

func newWordTokenizer(name, variant string, cut func(string) []string) (Tokenizer, error) {
	switch variant {
	case "words":
		return &wordTokenizer{name: name, cut: cut}, nil
	case "dual":
		return &wordTokenizer{name: name, dual: true, cut: cut}, nil
	case "wordgrams":
		return &wordTokenizer{name: name, gramsPerWord: true, cut: cut}, nil
	default:
		return nil, errVariant(variant)
	}
}

func (t *wordTokenizer) Name() string { return t.name }

func (t *wordTokenizer) Init() error {
	t.inited = true
	return nil
}

func (t *wordTokenizer) Tokenize(text string) Tokens {
	text = normalizeText(text)
	cjkRuns, latinRuns := splitRuns(text)
	var out Tokens
	for _, run := range latinRuns {
		out.Words = append(out.Words, latinForms(run)...)
	}
	for _, run := range cjkRuns {
		words := t.cut(run)
		for _, w := range words {
			w = strings.TrimSpace(w)
			if w == "" || strings.ContainsAny(w, " \t\r\n") {
				continue
			}
			out.Words = append(out.Words, w)
		}
		if t.dual {
			out.Grams = append(out.Grams, cjkBigrams(run)...)
		}
		if t.gramsPerWord {
			for _, w := range words {
				if len([]rune(w)) >= 2 && strings.IndexFunc(w, isCJK) >= 0 {
					out.Grams = append(out.Grams, cjkBigrams(w)...)
				}
			}
		}
	}
	return out
}
