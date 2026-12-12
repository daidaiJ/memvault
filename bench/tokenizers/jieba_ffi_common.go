//go:build jiebapurego

package main

import (
	"strings"
	"unsafe"
)

type jiebaFFI struct {
	tokenize func(text unsafe.Pointer, length uintptr, mode uint32, out unsafe.Pointer, cap uintptr) uintptr
}

func (j *jiebaFFI) cut(s string) []string {
	if s == "" {
		return nil
	}
	in := []byte(s)
	needed := j.tokenize(unsafe.Pointer(&in[0]), uintptr(len(in)), 0, nil, 0)
	if needed == 0 {
		return nil
	}
	out := make([]byte, int(needed))
	got := j.tokenize(unsafe.Pointer(&in[0]), uintptr(len(in)), 0, unsafe.Pointer(&out[0]), uintptr(len(out)))
	if got == 0 || got > uintptr(len(out)) {
		return nil
	}
	return strings.Split(string(out[:got]), "\n")
}
