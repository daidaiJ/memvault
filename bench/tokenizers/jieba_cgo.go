//go:build jiebacgo && cgo

package main

/*
#cgo linux LDFLAGS: -L${SRCDIR}/third_party/jieba/linux_amd64 -lmv_jieba_ffi
#cgo windows LDFLAGS: -L${SRCDIR}/third_party/jieba/windows_amd64 -lmv_jieba_ffi
#include <stdint.h>
#include <stddef.h>

size_t mv_init(void);
size_t mv_tokenize(const uint8_t *text, size_t len, uint32_t mode, uint8_t *out, size_t cap);
*/
import "C"

import (
	"strings"
	"unsafe"
)

func init() {
	registerTokenizer("jieba-cgo", func(variant string) (Tokenizer, error) {
		C.mv_init()
		registerPing("jieba-cgo", func() { C.mv_init() })
		ffi := cgoJieba{}
		base, err := newWordTokenizer("jieba-cgo", variant, ffi.cut)
		if err != nil {
			return nil, err
		}
		return base, nil
	})
}

type cgoJieba struct{}

func (cgoJieba) cut(s string) []string {
	if s == "" {
		return nil
	}
	in := []byte(s)
	needed := C.mv_tokenize((*C.uint8_t)(unsafe.Pointer(&in[0])), C.size_t(len(in)), 0, nil, 0)
	if needed == 0 {
		return nil
	}
	out := make([]byte, int(needed))
	got := C.mv_tokenize((*C.uint8_t)(unsafe.Pointer(&in[0])), C.size_t(len(in)), 0,
		(*C.uint8_t)(unsafe.Pointer(&out[0])), C.size_t(len(out)))
	if got == 0 || got > C.size_t(len(out)) {
		return nil
	}
	return strings.Split(string(out[:got]), "\n")
}
