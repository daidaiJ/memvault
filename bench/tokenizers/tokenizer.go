package main

import (
	"fmt"
	"sort"
	"strings"
	"unicode"
)

// Tokens is the pre-tokenised form written to SQLite. Words keeps the
// tokenizer's segmentation (plus normalised Latin identifiers); Grams keeps
// overlapping CJK bigrams so a query can fall back to substring matching.
type Tokens struct {
	Words []string
	Grams []string
}

type Tokenizer interface {
	Name() string
	Init() error
	Tokenize(text string) Tokens
}

var jiebaLibFlag string

var callPings = map[string]func(){}

func registerPing(name string, f func()) { callPings[name] = f }

var tokenizers = map[string]func(variant string) (Tokenizer, error){
	"baseline": func(variant string) (Tokenizer, error) {
		if variant != "" && variant != "grams" {
			return nil, fmt.Errorf("baseline supports only -variant grams")
		}
		return baselineTokenizer{}, nil
	},
}

func registerTokenizer(name string, f func(variant string) (Tokenizer, error)) {
	tokenizers[name] = f
}

func errVariant(variant string) error {
	return fmt.Errorf("unknown -variant %q (want words or dual)", variant)
}

func newTokenizer(name, variant string) (Tokenizer, error) {
	f, ok := tokenizers[name]
	if !ok {
		return nil, fmt.Errorf("route %q was not compiled in; available: %s", name, strings.Join(routeNames(), ", "))
	}
	if variant == "" {
		variant = "dual"
	}
	return f(variant)
}

func routeNames() []string {
	out := make([]string, 0, len(tokenizers))
	for name := range tokenizers {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// normalizeText folds full-width ASCII and lower-cases Latin text. CJK and
// punctuation pass through unchanged; punctuation becomes a run boundary.
func normalizeText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 0xFF01 && r <= 0xFF5E:
			r = r - 0xFF01 + 0x21
		case r == 0x3000:
			r = ' '
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

func isCJK(r rune) bool {
	if unicode.Is(unicode.Han, r) {
		return true
	}
	switch {
	case r >= 0x3040 && r <= 0x30ff:
		return true
	case r >= 0xac00 && r <= 0xd7af:
		return true
	case r >= 0xf900 && r <= 0xfaff:
		return true
	}
	return false
}

func isLatinTokenRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '+' || r == '#' || r == '.' || r == '_' || r == '-' || r == '/'
}

// splitRuns separates CJK and Latin runs. Connector characters stay in the
// Latin run so identifiers such as Qwen3-Embedding and CI/CD survive.
func splitRuns(s string) (cjkRuns, latinRuns []string) {
	var buf []rune
	cur := 0 // 0 = none, 1 = CJK, 2 = Latin
	flush := func() {
		if len(buf) == 0 {
			return
		}
		if cur == 1 {
			cjkRuns = append(cjkRuns, string(buf))
		} else {
			latinRuns = append(latinRuns, string(buf))
		}
		buf = buf[:0]
	}
	for _, r := range s {
		var next int
		switch {
		case isCJK(r):
			next = 1
		case isLatinTokenRune(r):
			next = 2
		default:
			flush()
			cur = 0
			continue
		}
		if cur != 0 && cur != next {
			flush()
		}
		cur = next
		buf = append(buf, r)
	}
	flush()
	return cjkRuns, latinRuns
}

// latinForms expands an identifier into its full, compact and component
// spellings. The caller indexes all forms so "JuiceFS", "juice" and "fs" all
// reach the same document.
func latinForms(raw string) []string {
	raw = strings.TrimSpace(strings.Trim(raw, ".,;:!?()[]{}<>\"'`"))
	if raw == "" {
		return nil
	}
	lower := strings.ToLower(raw)
	// C++ and C# lose their meaning under unicode61; map them to searchable
	// aliases before component splitting.
	switch lower {
	case "c++", "cpp":
		return []string{"cpp"}
	case "c#", "csharp":
		return []string{"csharp"}
	}
	raw = strings.Trim(raw, "+#._-/")
	lower = strings.Trim(lower, "+#._-/")
	if lower == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		if len([]rune(s)) < 2 || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}

	if !strings.ContainsAny(lower, "+#._-/") {
		add(lower)
	}
	for _, part := range strings.FieldsFunc(lower, func(r rune) bool {
		return r == '+' || r == '#' || r == '.' || r == '_' || r == '-' || r == '/'
	}) {
		add(part)
	}
	compact := strings.NewReplacer("+", "", "#", "", ".", "", "_", "", "-", "", "/", "").Replace(lower)
	add(compact)
	for _, part := range splitCamel(raw) {
		add(strings.ToLower(part))
	}
	return out
}

// splitCamel finds component words in an identifier before lower-casing:
// JuiceFS -> Juice, FS; Qwen3Embedding -> Qwen3, Embedding.
func splitCamel(s string) []string {
	runes := []rune(s)
	var out []string
	start := 0
	flush := func(end int) {
		if end > start {
			out = append(out, string(runes[start:end]))
		}
		start = end
	}
	for i := 1; i < len(runes); i++ {
		prev, cur := runes[i-1], runes[i]
		nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
		switch {
		case unicode.IsUpper(cur) && (unicode.IsLower(prev) || unicode.IsDigit(prev)):
			flush(i)
		case unicode.IsUpper(cur) && unicode.IsUpper(prev) && nextLower:
			flush(i)
		case unicode.IsDigit(cur) && unicode.IsLetter(prev):
			// Keep Qwen3 together; split only when the digit starts a new
			// segment such as GPT4Turbo -> GPT4, Turbo.
		}
	}
	flush(len(runes))
	return out
}

func cjkBigrams(run string) []string {
	runes := []rune(run)
	if len(runes) < 2 {
		if len(runes) == 1 {
			return []string{run}
		}
		return nil
	}
	out := make([]string, 0, len(runes)-1)
	for i := 0; i+1 < len(runes); i++ {
		out = append(out, string(runes[i:i+2]))
	}
	return out
}

func dedup(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func tokensForText(text string) Tokens {
	text = normalizeText(text)
	cjkRuns, latinRuns := splitRuns(text)
	var out Tokens
	for _, run := range cjkRuns {
		out.Grams = append(out.Grams, cjkBigrams(run)...)
	}
	for _, run := range latinRuns {
		out.Words = append(out.Words, latinForms(run)...)
	}
	return out
}
