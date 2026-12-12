//go:build !jiebapurego

package main

// cjkQueryAlternatives is empty in the default build: CJK runs stay whole
// phrase queries over the bigram column.
func cjkQueryAlternatives(string) []string { return nil }
