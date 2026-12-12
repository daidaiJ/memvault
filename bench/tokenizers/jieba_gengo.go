//go:build jiebago && amd64

package main

import (
	"fmt"
	"strings"
	"unsafe"

	"github.com/can1357/gengo/gengort"
)

func init() {
	registerTokenizer("jieba-gengo", func(variant string) (Tokenizer, error) {
		libPath := resolveJiebaLib()
		if libPath == "" {
			return nil, fmt.Errorf("jieba shared library not found; set MV_JIEBA_LIB or -lib")
		}
		lib := gengort.NewLibrary(libPath)
		if _, err := lib.LoadFrom(libPath); err != nil {
			return nil, fmt.Errorf("load %s: %w", libPath, err)
		}
		initProc := lib.Import("mv_init")
		initProc.Call0()
		registerPing("jieba-gengo", func() { initProc.Call0() })
		tok := lib.Import("mv_tokenize")
		base, err := newWordTokenizer("jieba-gengo", variant, func(s string) []string {
			return gengoCut(&tok, s)
		})
		if err != nil {
			return nil, err
		}
		return base, nil
	})
}

func gengoCut(proc *gengort.Proc, s string) []string {
	if s == "" {
		return nil
	}
	in := []byte(s)
	needed := proc.Call5(uintptr(unsafe.Pointer(&in[0])), uintptr(len(in)), 0, 0, 0)
	if needed == 0 {
		return nil
	}
	out := make([]byte, int(needed))
	got := proc.Call5(uintptr(unsafe.Pointer(&in[0])), uintptr(len(in)), 0,
		uintptr(unsafe.Pointer(&out[0])), uintptr(len(out)))
	if got == 0 || got > uintptr(len(out)) {
		return nil
	}
	return strings.Split(string(out[:got]), "\n")
}
