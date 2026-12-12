package main

import (
	"strings"
	"unicode"
)

// isCJK reports whether r belongs to a script that unicode61 keeps inside one
// token. Those runs need bigram expansion to become substring-searchable.
func isCJK(r rune) bool {
	if unicode.Is(unicode.Han, r) {
		return true
	}
	switch {
	case r >= 0x3040 && r <= 0x30ff: // kana
		return true
	case r >= 0xac00 && r <= 0xd7af: // hangul
		return true
	case r >= 0xf900 && r <= 0xfaff: // compatibility ideographs
		return true
	}
	return false
}

// bigrams expands every CJK run into overlapping two-character tokens. Latin
// words and digits are left alone; unicode61 already splits those correctly.
func bigrams(s string) string {
	var out []string
	var run []rune
	flush := func() {
		if len(run) == 0 {
			return
		}
		if len(run) == 1 {
			out = append(out, string(run))
		} else {
			for i := 0; i+1 < len(run); i++ {
				out = append(out, string(run[i:i+2]))
			}
		}
		run = run[:0]
	}
	for _, r := range s {
		if isCJK(r) {
			run = append(run, r)
			continue
		}
		flush()
	}
	flush()
	return strings.Join(out, " ")
}

type queryTerm struct {
	text string
	cjk  bool
}

// parseQuery splits free text into the terms a search requires. CJK runs stay
// whole so they can be matched against the tag text; latin words are lowered
// and stripped of punctuation.
func parseQuery(text string) []queryTerm {
	var out []queryTerm
	for _, tok := range strings.Fields(text) {
		for _, segment := range splitScripts(tok) {
			if segment == "" {
				continue
			}
			if isCJK([]rune(segment)[0]) {
				out = append(out, queryTerm{segment, true})
				continue
			}
			word := strings.ToLower(strings.TrimFunc(segment, func(r rune) bool {
				return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
			}))
			if len([]rune(word)) < 2 {
				continue
			}
			out = append(out, queryTerm{word, false})
		}
	}
	return out
}

// ftsQuery turns free text into an FTS5 MATCH expression. CJK runs become
// phrase queries over the bigram column; latin tokens become prefix queries.
// Terms are AND-ed, mirroring the usual "all words must appear" expectation.
func ftsQuery(text string) (string, bool) {
	var parts []string
	hasCJK := false
	for _, term := range parseQuery(text) {
		if term.cjk {
			hasCJK = true
			if alts := cjkQueryAlternatives(term.text); len(alts) > 0 {
				alts = append(alts, cjkPhrase(term.text))
				parts = append(parts, "("+strings.Join(alts, " OR ")+")")
				continue
			}
			parts = append(parts, cjkPhrase(term.text))
			continue
		}
		parts = append(parts, quote(term.text)+"*")
	}
	if len(parts) == 0 {
		return "", hasCJK
	}
	return strings.Join(parts, " AND "), hasCJK
}

// queryTerms is the same tokenisation the MATCH expression uses, reused so the
// rerank measures tag overlap against exactly what the query asked for.
func queryTerms(text string) []string {
	terms := parseQuery(text)
	out := make([]string, 0, len(terms))
	for _, term := range terms {
		out = append(out, term.text)
	}
	return out
}

func cjkPhrase(segment string) string {
	runes := []rune(segment)
	if len(runes) == 1 {
		return quote(string(runes))
	}
	var grams []string
	for i := 0; i+1 < len(runes); i++ {
		grams = append(grams, string(runes[i:i+2]))
	}
	return quote(strings.Join(grams, " "))
}

func quote(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// splitScripts splits a token at CJK / non-CJK boundaries so a mixed token
// like "example网关" becomes two query parts.
func splitScripts(tok string) []string {
	var out []string
	var buf []rune
	cur := false
	started := false
	for _, r := range tok {
		c := isCJK(r)
		if started && c != cur {
			out = append(out, string(buf))
			buf = buf[:0]
		}
		started = true
		cur = c
		buf = append(buf, r)
	}
	if len(buf) > 0 {
		out = append(out, string(buf))
	}
	return out
}

// likeFallback builds a LIKE pattern list used when FTS5 rejects the query or
// when the query is a single CJK character (too short for bigrams).
func likePatterns(text string) []string {
	var out []string
	for _, tok := range strings.Fields(strings.ToLower(text)) {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		out = append(out, "%"+strings.ReplaceAll(tok, "%", `\%`)+"%")
	}
	return out
}

func tagsForFTS(tags []string) string {
	clean := make([]string, 0, len(tags))
	for _, t := range tags {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		clean = append(clean, strings.ReplaceAll(t, " ", "_"))
	}
	raw := strings.Join(clean, " ")
	if grams := bigrams(raw); grams != "" {
		return raw + " " + grams
	}
	return raw
}

func gramsForFTS(title, body string) string {
	g := bigrams(body)
	if tg := bigrams(title); tg != "" {
		if g == "" {
			return tg
		}
		return g + " " + tg
	}
	return g
}
