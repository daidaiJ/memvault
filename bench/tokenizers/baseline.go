package main

// baselineTokenizer reproduces memvault's current searchable text: CJK
// bigrams plus normalised Latin tokens. It is the zero-dependency control.
type baselineTokenizer struct{}

func (baselineTokenizer) Name() string { return "baseline" }

func (baselineTokenizer) Init() error { return nil }

func (baselineTokenizer) Tokenize(text string) Tokens {
	return tokensForText(text)
}
