//go:build jiebapurego && windows

package main

import (
	"fmt"
	"syscall"

	"github.com/ebitengine/purego"
)

func loadJiebaLib(path string) error {
	dll := syscall.NewLazyDLL(path)
	initProc := dll.NewProc("mv_init")
	if err := initProc.Find(); err != nil {
		return fmt.Errorf("find mv_init in %s: %w", path, err)
	}
	tokProc := dll.NewProc("mv_tokenize")
	if err := tokProc.Find(); err != nil {
		return fmt.Errorf("find mv_tokenize in %s: %w", path, err)
	}
	purego.RegisterFunc(&jiebaInitFn, initProc.Addr())
	purego.RegisterFunc(&jiebaTokenize, tokProc.Addr())
	return nil
}
