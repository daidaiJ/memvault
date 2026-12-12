package main

import (
	"os"
	"path/filepath"
	"runtime"
)

func resolveJiebaLib() string {
	if jiebaLibFlag != "" {
		return jiebaLibFlag
	}
	if v := os.Getenv("MV_JIEBA_LIB"); v != "" {
		return v
	}
	dir := runtime.GOOS + "_" + runtime.GOARCH
	name := "libmv_jieba_ffi.so"
	if runtime.GOOS == "windows" {
		name = "mv_jieba_ffi.dll"
	}
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		base := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(base, "third_party", "jieba", dir, name),
			filepath.Join(base, "..", "..", "third_party", "jieba", dir, name),
			filepath.Join(base, "..", "third_party", "jieba", dir, name),
		)
	}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(wd, "third_party", "jieba", dir, name))
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}
