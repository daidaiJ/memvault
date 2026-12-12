//go:build jiebapurego && !windows

package main

import (
	"fmt"

	"github.com/ebitengine/purego"
)

func loadJiebaLib(path string) error {
	handle, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return fmt.Errorf("dlopen %s: %w", path, err)
	}
	initSym, err := purego.Dlsym(handle, "mv_init")
	if err != nil {
		return fmt.Errorf("dlsym mv_init: %w", err)
	}
	tokSym, err := purego.Dlsym(handle, "mv_tokenize")
	if err != nil {
		return fmt.Errorf("dlsym mv_tokenize: %w", err)
	}
	purego.RegisterFunc(&jiebaInitFn, initSym)
	purego.RegisterFunc(&jiebaTokenize, tokSym)
	return nil
}
