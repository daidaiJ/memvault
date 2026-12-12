//go:build jiebapurego && !windows

package main

import (
	"fmt"
	"unsafe"

	"github.com/ebitengine/purego"
)

func init() {
	registerTokenizer("jieba-purego", func(variant string) (Tokenizer, error) {
		libPath := resolveJiebaLib()
		if libPath == "" {
			return nil, fmt.Errorf("jieba shared library not found; set MV_JIEBA_LIB or -lib")
		}
		handle, err := purego.Dlopen(libPath, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			return nil, fmt.Errorf("dlopen %s: %w", libPath, err)
		}
		var initFn func() uintptr
		initSym, err := purego.Dlsym(handle, "mv_init")
		if err != nil {
			return nil, fmt.Errorf("dlsym mv_init: %w", err)
		}
		purego.RegisterFunc(&initFn, initSym)
		initFn()
		registerPing("jieba-purego", func() { initFn() })
		var fn func(unsafe.Pointer, uintptr, uint32, unsafe.Pointer, uintptr) uintptr
		sym, err := purego.Dlsym(handle, "mv_tokenize")
		if err != nil {
			return nil, fmt.Errorf("dlsym mv_tokenize: %w", err)
		}
		purego.RegisterFunc(&fn, sym)
		base, err := newWordTokenizer("jieba-purego", variant, (&jiebaFFI{tokenize: fn}).cut)
		if err != nil {
			return nil, err
		}
		return base, nil
	})
}
