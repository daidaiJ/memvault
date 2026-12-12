//go:build jiebapurego

package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unsafe"
)

var (
	jiebaOnce     sync.Once
	jiebaInitErr  error
	jiebaWarnOnce sync.Once

	jiebaInitFn   func() uintptr
	jiebaTokenize func(unsafe.Pointer, uintptr, uint32, unsafe.Pointer, uintptr) uintptr
)

func jiebaEnabled() bool {
	return strings.EqualFold(os.Getenv("MV_TOKENIZER"), "jieba")
}

func resolveJiebaLib() string {
	if p := os.Getenv("MV_JIEBA_LIB"); p != "" {
		return p
	}
	name := "libmv_jieba_ffi.so"
	if runtime.GOOS == "windows" {
		name = "mv_jieba_ffi.dll"
	}
	dir := runtime.GOOS + "_" + runtime.GOARCH
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		base := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(base, name),
			filepath.Join(base, "third_party", "jieba", dir, name),
		)
	}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates,
			filepath.Join(wd, name),
			filepath.Join(wd, "third_party", "jieba", dir, name),
		)
	}
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

func initJieba() error {
	jiebaOnce.Do(func() {
		path := resolveJiebaLib()
		if path == "" {
			jiebaInitErr = fmt.Errorf("shared library not found; set MV_JIEBA_LIB")
			return
		}
		if err := loadJiebaLib(path); err != nil {
			jiebaInitErr = err
			return
		}
		if rc := jiebaInitFn(); rc != 0 {
			jiebaInitErr = fmt.Errorf("mv_init returned %d", rc)
			return
		}
		log.Printf("jieba query tokenizer enabled (%s)", path)
	})
	return jiebaInitErr
}

func jiebaCut(text string) ([]string, error) {
	if err := initJieba(); err != nil {
		return nil, err
	}
	in := []byte(text)
	var inPtr unsafe.Pointer
	if len(in) > 0 {
		inPtr = unsafe.Pointer(&in[0])
	}
	buf := make([]byte, len(in)*4+64)
	n := jiebaTokenize(inPtr, uintptr(len(in)), 1, unsafe.Pointer(&buf[0]), uintptr(len(buf)))
	if int(n) > len(buf) {
		buf = make([]byte, n)
		n = jiebaTokenize(inPtr, uintptr(len(in)), 1, unsafe.Pointer(&buf[0]), uintptr(len(buf)))
	}
	if int(n) > len(buf) {
		return nil, fmt.Errorf("mv_tokenize returned %d bytes for a %d-byte buffer", n, len(buf))
	}
	return strings.Split(string(buf[:n]), "\n"), nil
}

// cjkQueryAlternatives turns a CJK run into jieba word-level phrases over the
// bigram column. The original whole-run phrase is OR-ed by the caller, so
// exact matches keep their precision.
func cjkQueryAlternatives(segment string) []string {
	if !jiebaEnabled() {
		return nil
	}
	words, err := jiebaCut(segment)
	if err != nil {
		jiebaWarnOnce.Do(func() {
			fmt.Fprintf(os.Stderr, "memvault: jieba unavailable, using bigram query: %v\n", err)
		})
		return nil
	}
	seen := make(map[string]bool, len(words))
	out := make([]string, 0, len(words))
	for _, w := range words {
		w = strings.TrimSpace(w)
		runes := []rune(w)
		if len(runes) < 2 {
			continue
		}
		pureCJK := true
		for _, r := range runes {
			if !isCJK(r) {
				pureCJK = false
				break
			}
		}
		if !pureCJK {
			continue
		}
		grams := bigrams(w)
		if grams == "" || seen[grams] {
			continue
		}
		seen[grams] = true
		out = append(out, quote(grams))
	}
	return out
}
