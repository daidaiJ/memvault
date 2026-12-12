# mv-jieba-ffi

Optional C ABI build of [jieba-rs](https://github.com/messense/jieba-rs) 0.12.0
(MIT) used by the memvault tokenizer bake-off. The default memvault build does
not load or require this library.

## Artifacts

| Path | Platform | Notes |
|---|---|---|
| `linux_amd64/libmv_jieba_ffi.so` | Linux amd64 | built on Ubuntu 22.04, glibc >= 2.34; depends on libgcc_s, libm, libc |
| `windows_amd64/mv_jieba_ffi.dll` | Windows amd64 | MSVC target with static CRT; no VCRUNTIME140 dependency |
| `windows_amd64/libmv_jieba_ffi.dll.a` | Windows amd64 | MinGW import library for cgo |
| `include/mv_jieba_ffi.h` | all | C ABI declarations |

Linux was built on glibc 2.35 and requires at least GLIBC_2.34, so Debian 12+
and Ubuntu 22.04+ work. The Windows DLL was built with
`-C target-feature=+crt-static` and only imports KERNEL32/ntdll.

## C ABI

```c
size_t mv_init(void);
size_t mv_tokenize(const uint8_t *text, size_t len, uint32_t mode,
                   uint8_t *out, size_t cap);
```

`mv_tokenize` returns the required byte count. Call it once with `out = NULL`
and `cap = 0` to size the buffer, then again with the allocated buffer. Tokens
are separated by `\n`; the output is not NUL-terminated. `mode=0` is default
cut, `mode=1` is search cut. The engine is process-global and loaded on first
use; `mv_init` warms the dictionary.

## Bindings in this repo

- cgo: `bench/tokenizers/jieba_cgo.go`
- purego: `bench/tokenizers/jieba_purego_unix.go`,
  `bench/tokenizers/jieba_purego_windows.go`
- goffi, JupiterRider/ffi, gengo live in the same directory behind build tags.

## Rebuild

Linux (run inside a glibc 2.34+ environment for a compatible `.so`):

```sh
cd bench/tokenizers/ffi
cargo build --release
cp target/release/libmv_jieba_ffi.so ../third_party/jieba/linux_amd64/
```

Windows (MSVC toolchain, static CRT):

```powershell
cd bench/tokenizers/ffi
$env:RUSTFLAGS = "-C target-feature=+crt-static"
cargo build --release
copy target\release\mv_jieba_ffi.dll ..\third_party\jieba\windows_amd64\
gendef ..\third_party\jieba\windows_amd64\mv_jieba_ffi.dll
dlltool -d mv_jieba_ffi.def -l ..\third_party\jieba\windows_amd64\libmv_jieba_ffi.dll.a -D mv_jieba_ffi.dll
```

`gendef` and `dlltool` are part of MinGW/LLVM. The import library is only
needed by the cgo binding; purego loads the DLL directly.
