//go:build jiebgoffi

package main

import (
	"fmt"
	"strings"
	"unsafe"

	"github.com/go-webgpu/goffi/ffi"
	"github.com/go-webgpu/goffi/types"
)

type goffiJieba struct {
	fn   unsafe.Pointer
	cif  types.CallInterface
	args []unsafe.Pointer
}

func init() {
	registerTokenizer("jieba-goffi", func(variant string) (Tokenizer, error) {
		libPath := resolveJiebaLib()
		if libPath == "" {
			return nil, fmt.Errorf("jieba shared library not found; set MV_JIEBA_LIB or -lib")
		}
		handle, err := ffi.LoadLibrary(libPath)
		if err != nil {
			return nil, fmt.Errorf("load %s: %w", libPath, err)
		}
		initSym, err := ffi.GetSymbol(handle, "mv_init")
		if err != nil {
			return nil, fmt.Errorf("symbol mv_init: %w", err)
		}
		var initCif types.CallInterface
		if err := ffi.PrepareCallInterface(&initCif, types.DefaultCall, types.UInt64TypeDescriptor, nil); err != nil {
			return nil, err
		}
		var initRet uint64
		if _, err := ffi.CallFunction(&initCif, initSym, unsafe.Pointer(&initRet), nil); err != nil {
			return nil, fmt.Errorf("mv_init: %w", err)
		}
		registerPing("jieba-goffi", func() {
			var r uint64
			ffi.CallFunction(&initCif, initSym, unsafe.Pointer(&r), nil)
		})
		sym, err := ffi.GetSymbol(handle, "mv_tokenize")
		if err != nil {
			return nil, fmt.Errorf("symbol mv_tokenize: %w", err)
		}
		j := &goffiJieba{fn: sym, args: make([]unsafe.Pointer, 5)}
		err = ffi.PrepareCallInterface(&j.cif, types.DefaultCall, types.UInt64TypeDescriptor, []*types.TypeDescriptor{
			types.PointerTypeDescriptor,
			types.UInt64TypeDescriptor,
			types.UInt32TypeDescriptor,
			types.PointerTypeDescriptor,
			types.UInt64TypeDescriptor,
		})
		if err != nil {
			return nil, err
		}
		base, err := newWordTokenizer("jieba-goffi", variant, j.cut)
		if err != nil {
			return nil, err
		}
		return base, nil
	})
}

func (j *goffiJieba) cut(s string) []string {
	if s == "" {
		return nil
	}
	in := []byte(s)
	inPtr := unsafe.Pointer(&in[0])
	length := uint64(len(in))
	mode := uint32(0)
	var nilOut unsafe.Pointer
	var zeroCap uint64
	j.args[0] = unsafe.Pointer(&inPtr)
	j.args[1] = unsafe.Pointer(&length)
	j.args[2] = unsafe.Pointer(&mode)
	j.args[3] = unsafe.Pointer(&nilOut)
	j.args[4] = unsafe.Pointer(&zeroCap)
	var needed uint64
	if _, err := ffi.CallFunction(&j.cif, j.fn, unsafe.Pointer(&needed), j.args); err != nil || needed == 0 {
		return nil
	}
	out := make([]byte, int(needed))
	outPtr := unsafe.Pointer(&out[0])
	gotCap := needed
	j.args[0] = unsafe.Pointer(&inPtr)
	j.args[1] = unsafe.Pointer(&length)
	j.args[2] = unsafe.Pointer(&mode)
	j.args[3] = unsafe.Pointer(&outPtr)
	j.args[4] = unsafe.Pointer(&gotCap)
	var got uint64
	if _, err := ffi.CallFunction(&j.cif, j.fn, unsafe.Pointer(&got), j.args); err != nil || got == 0 || got > needed {
		return nil
	}
	return strings.Split(string(out[:got]), "\n")
}
