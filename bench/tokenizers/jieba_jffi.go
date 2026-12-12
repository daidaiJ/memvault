//go:build jiebajffi

package main

import (
	"fmt"
	"strings"
	"unsafe"

	jffi "github.com/jupiterrider/ffi"
)

type jffiJieba struct {
	fn jffi.Fun
}

func init() {
	registerTokenizer("jieba-jffi", func(variant string) (Tokenizer, error) {
		libPath := resolveJiebaLib()
		if libPath == "" {
			return nil, fmt.Errorf("jieba shared library not found; set MV_JIEBA_LIB or -lib")
		}
		lib, err := jffi.Load(libPath)
		if err != nil {
			return nil, fmt.Errorf("load %s: %w", libPath, err)
		}
		initFn, err := lib.Prep("mv_init", &jffi.TypeUint64)
		if err != nil {
			return nil, fmt.Errorf("prep mv_init: %w", err)
		}
		var initRet uint64
		initFn.Call(&initRet)
		registerPing("jieba-jffi", func() {
			var r uint64
			initFn.Call(&r)
		})
		fn, err := lib.Prep("mv_tokenize", &jffi.TypeUint64,
			&jffi.TypePointer, &jffi.TypeUint64, &jffi.TypeUint32, &jffi.TypePointer, &jffi.TypeUint64)
		if err != nil {
			return nil, fmt.Errorf("prep mv_tokenize: %w", err)
		}
		base, err := newWordTokenizer("jieba-jffi", variant, (&jffiJieba{fn: fn}).cut)
		if err != nil {
			return nil, err
		}
		return base, nil
	})
}

func (j *jffiJieba) cut(s string) []string {
	if s == "" {
		return nil
	}
	in := []byte(s)
	inPtr := unsafe.Pointer(&in[0])
	length := uint64(len(in))
	mode := uint32(0)
	var nilOut unsafe.Pointer
	var zeroCap uint64
	var needed uint64
	j.fn.Call(&needed, &inPtr, &length, &mode, &nilOut, &zeroCap)
	if needed == 0 {
		return nil
	}
	out := make([]byte, int(needed))
	outPtr := unsafe.Pointer(&out[0])
	outCap := needed
	var got uint64
	j.fn.Call(&got, &inPtr, &length, &mode, &outPtr, &outCap)
	if got == 0 || got > needed {
		return nil
	}
	return strings.Split(string(out[:got]), "\n")
}
