# 分词器与 FFI 绑定对比 harness

独立 Go module，用来在同一份中文/混合语料上对比：

- 纯 Go CJK bigram（生产现状）
- `gse` 纯 Go 词典分词
- `jieba-rs` C ABI 共享库，经由 cgo / purego / goffi / JupiterRider/ffi / gengo 绑定

每个路线都跑同一套 tokenize 吞吐、FTS5 建索引、100 条标注查询的质量与延迟，
输出 JSON。结论与数据见 [`docs/tokenizer-bakeoff.md`](../../docs/tokenizer-bakeoff.md)。

## 目录

| 路径 | 内容 |
|---|---|
| `corpus.go` | 32 条基础记忆 + 100 条查询（标题/改写/短词/混合技术词） |
| `tokenizer.go` | 归一化、CJK/Latin 分 run、技术词展开、bigram |
| `eval.go` | FTS5 索引、BM25、Recall/nDCG、IDF/停用词实验、词表统计 |
| `third_party/jieba/` | 预编译 `.so` / `.dll`、头文件、校验和、重新构建说明 |
| `ffi/` | jieba-rs cdylib 的 Rust 源码 |
| `package_release.ps1` | 生成发布用平台包（`dist/`，已 gitignore） |

## 路线与构建标签

| `-route` | 构建标签 | 绑定层 | 额外依赖 |
|---|---|---|---|
| `baseline` | 无 | 纯 Go | 无 |
| `gse` | `gse` | 纯 Go | 无（词典编译进二进制） |
| `jieba-cgo` | `jiebacgo` | cgo | C 工具链、共享库 |
| `jieba-purego` | `jiebapurego` | purego `dlopen` | 共享库 |
| `jieba-goffi` | `jiebgoffi` | go-webgpu/goffi | 共享库 |
| `jieba-jffi` | `jiebajffi` | JupiterRider/ffi | 共享库 + 系统 libffi（Linux） |
| `jieba-gengo` | `jiebago` | can1357/gengo `gengort` | 共享库、仅 amd64 |

`jieba-gengo` 在 Linux/Go 1.27 上会 SIGSEGV，保留仅用于复现，不建议使用。

## 构建

Windows（PowerShell，cgo 需要 MSVC 或 MinGW）：

```powershell
cd bench/tokenizers
$env:CGO_ENABLED = "1"
go build -tags jiebacgo   -o mvtok-win-cgo.exe .
go build -tags jiebapurego -o mvtok-win-purego.exe .
go build -tags jiebgoffi  -o mvtok-win-goffi.exe .
go build -tags jiebajffi  -o mvtok-win-jffi.exe .
go build -tags jiebago    -o mvtok-win-gengo.exe .
go build -tags gse        -o mvtok-win-gse.exe .
go build                  -o mvtok-win-baseline.exe .
```

Linux：

```bash
cd bench/tokenizers
CGO_ENABLED=0 go build -tags jiebapurego -o mvtok-linux-purego .
CGO_ENABLED=0 go build -tags jiebgoffi  -o mvtok-linux-goffi .
CGO_ENABLED=0 go build -tags jiebajffi  -o mvtok-linux-jffi .
CGO_ENABLED=0 go build -tags gse        -o mvtok-linux-gse .
CGO_ENABLED=1 go build -tags jiebacgo   -o mvtok-linux-cgo .
CGO_ENABLED=0 go build                  -o mvtok-linux-baseline .
```

`jiebapurego` 可以交叉编译：

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -tags jiebapurego -o mvtok-linux-arm64 .
```

## 共享库查找顺序

1. `-lib <path>`
2. `MV_JIEBA_LIB` 环境变量
3. 可执行文件旁边的 `third_party/jieba/<goos>_<goarch>/`
4. 当前目录下的同一相对路径

Linux 库要求 glibc ≥ 2.34；Windows DLL 使用静态 CRT。校验和见
`third_party/jieba/SHA256SUMS`。

## 运行

```bash
./mvtok-linux-purego -route jieba-purego -docs 20000 \
  -repeat 1 -iters 3 -qmode plain
```

常用参数：

| 参数 | 默认 | 说明 |
|---|---|---|
| `-route` | `baseline` | 路线名，见上表 |
| `-variant` | `dual` | 词分词器：`words`、`dual`（全 CJK bigram）或 `wordgrams`（词内 bigram）；baseline 用 `grams` |
| `-docs` | 32 | 文档数；超过 32 时循环复制基础语料并编号 |
| `-dataset` | 空 | 外部语料目录，含 `corpus.jsonl` / `queries.jsonl`，覆盖合成语料 |
| `-doclimit` | 0 | 外部语料等距抽样文档数，0 = 全部 |
| `-qlimit` | 0 | 外部语料等距抽样查询数，0 = 全部 |
| `-maxdf` | 0 | 丢弃出现在超过该比例文档中的查询词，0 = 关闭 |
| `-qplan` | `or` | 查询计划：`or` 或 `and` |
| `-dump-ranks` | 空 | 写出每条查询的 top-50 ID，供离线 RRF |
| `-cpuprofile` | 空 | 只对查询阶段采 CPU profile |
| `-repeat` | 10 | tokenize 基准重复次数 |
| `-iters` | 20 | 每条查询的检索迭代次数 |
| `-qmode` | `plain` | `plain` / `stop` / `idf` / `idfstop` |
| `-callbench` | false | 20 万次 `mv_init()` 测 FFI 调用开销 |
| `-sample` | false | 打印一条混合句的分词结果 |
| `-keep-db` | false | 保留临时 SQLite 文件 |
| `-lib` | 空 | 覆盖共享库路径 |
| `-list` | false | 列出当前二进制编译进的路线 |

输出为 JSON，包含：

- `init_ms`、`binary_bytes`、`go_version`、`cgo_enabled`
- `tokenize`：docs/s、MB/s、ns/doc、tokens/doc、malloc/doc
- `call_ns`：FFI 调用中位数
- `index`：建索引时间、DB 字节、查询 p50/p95/p99、RPS、Recall@10、nDCG@10
- `index.vocab`：词表项数、原始/ID 词表字节、原始/varint token 流字节
- `memory`：Go heap、进程 RSS

## 外部测试集

`datasets/` 提供 T2Retrieval 的下载与转换脚本：

```bash
cd datasets && ./fetch_t2retrieval.sh
cd .. && ./mvtok-linux-baseline -route baseline -variant grams \
  -dataset datasets/data/t2retrieval -doclimit 20000 -qlimit 2000 \
  -repeat 1 -iters 3 -maxdf 0.05
```

数据口径、抽样方法和结果见 [`datasets/README.md`](datasets/README.md) 与
[`results/t2retrieval-20k/`](results/t2retrieval-20k/)。

## 复现矩阵

```bash
for r in baseline gse jieba-purego jieba-cgo jieba-goffi jieba-jffi; do
  ./mvtok-linux-$r -route $r -docs 20000 -repeat 1 -iters 3 > out/$r.json
done
```

`-docs 32 -repeat 20 -iters 20` 看质量与绑定开销；`-docs 20000` 看索引体积、
查询 p50/p95 和内存。20k 语料是 32 条基础文档的编号副本，只适合同口径相对比较。

**不要在 Debian 生产机上跑这些基准。** 该机 2C2G，只做功能 smoke、动态链接与
ABI 兼容性检查；性能数据在本地 Windows/WSL 采集。

## 重新构建共享库

```bash
cd ffi
cargo build --release
```

产物在 `ffi/target/release/`，复制到 `third_party/jieba/<platform>/` 后更新
`SHA256SUMS`。Windows 需要 MSVC 静态 CRT 重建，步骤见
`third_party/jieba/README.md`。

## 发布打包

```powershell
./package_release.ps1 -Version 0.1.0
```

在 `dist/` 生成合并包、Linux tar.gz、Windows zip 和 SHA256SUMS。资产挂在
memvault MCP server 的 GitHub Release 下，默认二进制不加载。
