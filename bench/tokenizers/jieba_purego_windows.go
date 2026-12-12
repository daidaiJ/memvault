//go:build jiebapurego && windows

package main

import (
	"fmt"
	"syscall"
	"unsafe"

	"github.com/ebitengine/purego"
)

func init() {
	registerTokenizer("jieba-purego", func(variant string) (Tokenizer, error) {
		libPath := resolveJiebaLib()
		if libPath == "" {
			return nil, fmt.Errorf("jieba shared library not found; set MV_JIEBA_LIB or -lib")
		}
		dll := syscall.NewLazyDLL(libPath)
		initProc := dll.NewProc("mv_init")
		if err := initProc.Find(); err != nil {
			return nil, fmt.Errorf("find mv_init in %s: %w", libPath, err)
		}
		var initFn func() uintptr
		purego.RegisterFunc(&initFn, initProc.Addr())
		initFn()
		registerPing("jieba-purego", func() { initFn() })
		tokProc := dll.NewProc("mv_tokenize")
		if err := tokProc.Find(); err != nil {
			return nil, fmt.Errorf("find mv_tokenize in %s: %w", libPath, err)
		}
		var fn func(unsafe.Pointer, uintptr, uint32, unsafe.Pointer, uintptr) uintptr
		purego.RegisterFunc(&fn, tokProc.Addr())
		base, err := newWordTokenizer("jieba-purego", variant, (&jiebaFFI{tokenize: fn}).cut)
		if err != nil {
			return nil, err
		}
		return base, nil
	})
}
