# 分词与 FFI 路线对比（2026-12-12）

- 状态：对比测试与 T2Retrieval 验证完成，默认路线已选定
- 关联交接：[`.handoff/cjk-bm25.md`](../.handoff/cjk-bm25.md)
- 压测环境：WSL Ubuntu 22.04，6 vCPU / 12 GiB，Go 1.27.1；Windows 11，Go 1.25.0
- **约束：没有在 Debian 生产机上跑 benchmark**；该机只做静态兼容性检查

## 0. 结论

1. **默认路线保持纯 Go bigram + 查询侧高 DF 词过滤，不引入任何 FFI。** 在
   20k T2Retrieval 上，baseline 加 `maxdf=0.05` 后 Recall@10 0.778→0.782、
   nDCG 0.685→0.688，p50 7.77→2.49ms、p95 23.76→5.99ms。jieba dual 同口径
   为 0.806/0.716、p50 4.13ms，Recall 只高 2.4pp，混合技术查询还回退，未达
   +10% 的转正门槛。
2. **如果后续真实评测证明词典分词有质量收益，可选路线用 `jieba-rs` + `purego`
   + 预编译 `.so/.dll`。** 不要求 CGO、可交叉编译 arm64，调用开销约 333 ns/次，
   相对单文档 25–40 µs 的分词耗时可以忽略。
3. **`cgo` 仍是调用开销最低、ABI 最稳的绑定**（约 37 ns/次），但需要 C 工具链、
   按平台构建，发布复杂度最高；只在“词典分词转正”后考虑。
4. **`goffi` / `JupiterRider/ffi` 不作为默认。** goffi 调用开销约 124 ns，但有
   已知的 Linux cgo 共存链接问题；ffi 约 188 ns，且 Linux 依赖系统 libffi。
5. **`gengo` 直接排除。** Windows 上调用约 10 ns，但 Linux/Go 1.27 下实测
   SIGSEGV；而且只支持 amd64。
6. **查询侧最有效的是高 DF 词过滤，不是 IDF/停用词。** FTS5 的 BM25 已经包含
   IDF；额外 IDF 覆盖重排 p50 +1ms、质量无变化。按语料 DF 砍掉公共词后，
   jieba dual 的 p50 41.2→4.1ms、p95 110.9→9.1ms，Recall/nDCG 不降。
7. **词法+词法的 RRF 没有增益。** baseline+jieba 的等权、加权 RRF 都低于
   jieba dual 单路；chat-memory-mcp 的隐式 AND 在 T2 长查询上 Recall 仅 0.07。
8. **词表枚举压缩只适合自定义前向索引。** token 流用 varint ID 可压到约 27%，
   但 FTS5 自身已有前缀压缩，不能把 73% 直接算成库体积收益；暂列 P2。

## 1. 测试矩阵

分词器 × 绑定层：

| 路线 | 分词器 | 绑定层 | 默认构建依赖 |
|---|---|---|---|
| `baseline` | bigram + Latin 技术词展开 | 纯 Go | 无 |
| `gse` | gse 1.3.3，`zh_s` 词典 | 纯 Go | 无 |
| `jieba-cgo` | jieba-rs 0.12.0 C ABI | cgo | C 工具链 + `.so/.dll` |
| `jieba-purego` | 同上 | purego 0.11.3 | 仅 `.so/.dll` |
| `jieba-goffi` | 同上 | go-webgpu/goffi 0.6.8 | 仅 `.so/.dll` |
| `jieba-jffi` | 同上 | JupiterRider/ffi 0.8.0 | `.so/.dll` + libffi |
| `jieba-gengo` | 同上 | can1357/gengo 0.2.0 `gengort` | 仅 `.so/.dll` |

所有 jieba 路线共用 `third_party/jieba/{linux_amd64,windows_amd64}` 下的同一个
C ABI 库；索引与查询都使用同一分词结果。评测集为 32 条基础记忆 + 100 条查询
（标题 32、改写 32、短词 18、混合技术词 18），固定标签。

## 2. 32 条文档：质量与绑定开销

同一台 WSL，`-docs 32 -repeat 20 -iters 20`，`plain` 查询：

| 路线 | 初始化 | 二进制 | 分词吞吐 | FFI 调用 | Go heap | RSS | Recall@10 | nDCG@10 | p95 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| baseline | 0 ms | 10.2 MB | 32.6k docs/s | — | 0.2 MB | 13.5 MB | 1.000 | 0.9963 | 0.30 ms |
| gse (`zh_s`) | 899 ms | 41.8 MB | 17.3k docs/s | — | 84.8 MB | 130.9 MB | 1.000 | 0.9963 | 0.41 ms |
| jieba-cgo | 181 ms | 10.0 MB | 28.1k docs/s | **36.9 ns** | 0.2 MB | 34.4 MB | 1.000 | 0.9963 | 0.40 ms |
| jieba-purego | 180 ms | 10.4 MB | 23.0k docs/s | **332.7 ns** | 0.2 MB | 34.6 MB | 1.000 | 0.9963 | 0.42 ms |
| jieba-goffi | 169 ms | 10.3 MB | 22.9k docs/s | **124.3 ns** | 0.2 MB | 34.9 MB | 1.000 | 0.9963 | 0.39 ms |
| jieba-jffi | 175 ms | 10.4 MB | 28.5k docs/s | **187.7 ns** | 0.2 MB | 33.5 MB | 1.000 | 0.9963 | 0.39 ms |
| jieba-gengo | — | — | Linux 崩溃 | Windows 10.2 ns | — | — | — | — | — |

调用开销为连续 20 万次 `mv_init()` 的中位数；分词吞吐随 CPU 频率有 10–20% 波动。
所有能够运行的路线在 100 条查询上质量完全一致。

Windows 同口径补充：

| 路线 | 分词吞吐 | FFI 调用 | 二进制 |
|---|---:|---:|---:|
| jieba-cgo | 32.4k docs/s | 64.5 ns | 13.3 MB |
| jieba-purego | 25.0k docs/s | 334.7 ns | 9.4 MB |
| jieba-goffi | 31.6k docs/s | 115.1 ns | 9.4 MB |
| jieba-jffi | 29.3k docs/s | 153.2 ns | 9.5 MB |
| jieba-gengo | 28.5k docs/s | **10.2 ns** | 9.7 MB |

gengo 在 Linux 上稳定复现 `SIGSEGV`（另一次运行是 split stack overflow），
不作为可用路线；它的优势只在 Windows amd64。

## 3. 20k 文档：索引与查询成本

32 条基础文档循环生成 20k 行，`-repeat 1 -iters 3`，同一台 WSL：

| 路线 | 建索引 | 入库吞吐 | 库体积 | Go heap | RSS | 查询 p50 | 查询 p95 | Recall@10 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| baseline | 2.91 s | 6.9k docs/s | **11.93 MB** | 0.2 MB | **26.0 MB** | **3.74 ms** | **11.24 ms** | 0.990 |
| gse (`zh_s`) | 4.49 s | 4.5k docs/s | 14.76 MB | 85.0 MB | 204.7 MB | 4.71 ms | 23.29 ms | 0.990 |
| jieba-purego | 3.93 s | 5.1k docs/s | 14.91 MB | 0.2 MB | 39.8 MB | 4.46 ms | 23.10 ms | 0.990 |
| jieba-cgo | 3.71 s | 5.4k docs/s | 14.91 MB | 0.2 MB | 43.4 MB | 4.43 ms | 23.11 ms | 0.990 |
| jieba-goffi | 4.08 s | 4.9k docs/s | 14.91 MB | 0.2 MB | 45.6 MB | 4.61 ms | 24.02 ms | 0.990 |
| jieba-jffi | 3.98 s | 5.0k docs/s | 14.91 MB | 0.2 MB | 46.2 MB | 4.57 ms | 23.03 ms | 0.990 |

20k 语料是 32 条基础文档的重复副本，库体积和质量只用于同口径相对比较，不代表
真实 20k 独立记忆的绝对值。即便如此，词典分词路线相对 baseline：

- 库体积 +25%
- 建索引时间 +27%～54%
- 查询 p50 +18%～26%，p95 约 +105%
- RSS +53%～8 倍（gse）

这与交接卡里的门槛（p95 增幅 ≤20%、索引体积 ≤30%）相比，p95 已经超限；
质量没有可观测收益。**因此默认路线不切换分词器。**

## 4. 查询侧 IDF / 停用词

在 baseline 上增加 `stop`、`idf`、`idfstop` 三种查询模式，20k 语料：

| 模式 | Recall@10 | nDCG@10 | p50 | p95 |
|---|---:|---:|---:|---:|
| plain | 0.990 | 0.990 | 3.74 ms | 11.24 ms |
| stop | 0.990 | 0.990 | 3.63 ms | 11.74 ms |
| idf | 0.990 | 0.990 | 4.75 ms | 13.17 ms |
| idfstop | 0.990 | 0.990 | 4.51 ms | 13.10 ms |

FTS5 `bm25()` 已经计算 IDF；额外的 IDF 覆盖重排在这套评测上没有质量收益，
只增加延迟。停用词过滤没有伤害，但也没有可测收益。两者保留为实验开关，
不进入默认查询路径。真实标注集建立后再判断是否值得开启。

## 5. 词表枚举压缩估算

20k 语料，按首次出现顺序分配 base36 ID，token 流用 varint：

| 路线 | 词表项 | 原始词表 | ID 词表 | 原始 token 流 | varint 流 | 压缩比 |
|---|---:|---:|---:|---:|---:|---:|
| baseline | 20,600 | 113 KB | 81 KB | 4.25 MB | 1.14 MB | 26.9% |
| gse | 20,663 | 114 KB | 81 KB | 6.47 MB | 1.75 MB | 27.1% |
| jieba | 20,699 | 114 KB | 81 KB | 6.49 MB | 1.80 MB | 27.8% |

这组数字只说明**自定义前向索引/倒排索引**可以用枚举 ID 显著压缩 token 流；
FTS5 的词表本身已有前缀压缩，不能把这 73% 直接套到 11.93 MB 的库体积上。
要拿到真实收益，需要单独的 ID 编码列/自定义 tokenizer，并保留词表映射表。
暂列 P2，不进入默认路线。

## 6. FFI 中转层评估

| 绑定层 | 调用开销 | 稳定性 | 平台/构建 | Debian 适配结论 |
|---|---:|---|---|---|
| cgo | 37 ns | 最稳，ABI 由编译器保证 | 需要 C 工具链，按平台构建 | 性能最好，发布成本最高 |
| purego | 333 ns | 成熟，API 简单 | 无 CGO，可交叉编译 linux/arm64、windows/amd64 | **可选路线首选** |
| goffi | 124 ns | 预 1.0；Linux 与其它 cgo 代码共存有已知链接问题 | 无 CGO，平台支持广 | 不作为默认 |
| JupiterRider/ffi | 188 ns | 依赖 libffi；Windows 内嵌、Linux 需系统库 | 无 CGO，但多一个运行时依赖 | 不作为默认 |
| gengo | 10 ns（Windows） | Linux/Go 1.27 SIGSEGV；仅 amd64 | 需要 Clang 生成绑定 | **排除** |

调用开销占单文档分词耗时（25–40 µs）不到 2%，所以端到端差异主要来自分词器
本身和 SQLite 写入，不来自绑定层。purego 多出的约 300 ns/次，在真实检索路径上
可以忽略；换来的是无 CGO、单命令交叉编译和更简单的发布。

## 7. 默认路线与后续

**默认：**

```text
纯 Go bigram + 技术词归一/展开
+ FTS5 BM25（生产权重 title 3.0 / body 1.0 / tags 10.0 / grams 0.5；
  本 harness 无 tags 列，用 3.0 / 1.0 / 0.3）
+ P0 查询侧（待落地）：phrase OR AND、覆盖度分档、标点边界、C++/C#/CI/CD 映射
+ 高 DF 查询词过滤（T2Retrieval 甜点 maxdf=0.05，备选 0.10）
+ 默认构建 CGO_ENABLED=0 -tags lius
```

**可选：**

```text
build tag: jiebapurego
引擎：jieba-rs 0.12.0 C ABI（third_party/jieba）
绑定：purego
产物：linux_amd64/libmv_jieba_ffi.so
      windows_amd64/mv_jieba_ffi.dll
```

可选路线只有在真实 100–300 条中文/混合评测集上达到以下门槛才转正：

- 长查询 Recall@10 相对 baseline +10%
- nDCG@10 不下降，短关键词 Recall@10 回退 ≤2%
- 20k 语料 p95 增幅 ≤20%，索引体积增幅 ≤30%
- 默认构建仍为纯 Go 单二进制

**发布资产：** 已发布预发布版
<https://github.com/daidaiJ/memvault/releases/tag/v0.1.4-tokenizer-preview.1>，
包含 linux/windows amd64 的 `memvault` 预览二进制、分词库，以及独立的
`memvault-jieba-ffi-v0.1.0-{linux,windows,all}-amd64` 包。默认 MCP server
仍是纯 Go bigram，不加载这些库。

## 8. 专业中文测试集（T2Retrieval）

T2Retrieval 来自 T2Ranking / DuReader，是 C-MTEB 的中文检索任务，带人工
相关性标注。全量 118,605 段落、22,812 查询、118,932 条 qrels。全量建 FTS5
临时库约 3GB、单轮超过 10 分钟，因此仓库结果用等距抽样 20k 段落 + 2k 查询；
下载与转换脚本见 `bench/tokenizers/datasets/`。

查询计划为 OR，BM25 `3.0/1.0/0.3`；`maxdf` 表示丢弃出现在超过该比例文档中的
查询词。`p50/p95` 为 1–3 次迭代的筛选值，差异在 3–10 倍量级。

| 配置 | Recall@10 | nDCG@10 | MRR | p50 ms | p95 ms | DB MB |
|---|---:|---:|---:|---:|---:|---:|
| baseline, df=0 | 0.7778 | 0.6851 | 0.6780 | 7.77 | 23.76 | 270.6 |
| baseline, df=0.05 | **0.7822** | **0.6882** | 0.6792 | **2.49** | **5.99** | 270.6 |
| jieba dual, df=0 | 0.7995 | 0.7183 | 0.7155 | 41.24 | 110.87 | 336.5 |
| jieba dual, df=0.05 | **0.8062** | 0.7164 | 0.7099 | 4.13 | 9.06 | 336.5 |
| jieba dual, df=0.10 | 0.8042 | **0.7212** | **0.7178** | 7.17 | 16.97 | 336.5 |
| jieba words, df=0 | 0.7786 | 0.6931 | 0.6902 | 32.60 | 86.63 | 89.0 |
| jieba wordgrams, df=0.10 | 0.7866 | 0.6937 | 0.6853 | 5.46 | 13.36 | 193.2 |

按查询形态（df=0.05）：

| 配置 | short | medium | long | mixed-medium |
|---|---:|---:|---:|---:|
| baseline Recall@10 | 0.7932 | 0.7728 | 0.8013 | **0.8103** |
| jieba dual Recall@10 | **0.8124** | **0.7975** | **0.8367** | 0.7759 |
| baseline nDCG@10 | 0.6586 | 0.6880 | 0.6916 | **0.7286** |
| jieba dual nDCG@10 | **0.7004** | **0.7210** | **0.7172** | 0.6923 |

词典分词在长查询上 Recall +3.5pp，但在混合技术查询上回退 3.4pp；整体相对
过滤后的 baseline 只高 2.4pp，低于 +10% 的转正门槛。

### 热点

`jieba dual, df=0, 500 queries` 的 CPU profile：

```text
79.84% cum  _fts5Bm25Function
36.95% cum  _fts5CacheInstArray
13.77% flat _fts5CacheInstArray
 8.96% cum  _sqlite3Fts5PoslistNext64
```

耗时在 FTS5 BM25 扫描公共词的 posting，不在分词器或 FFI。`maxdf` 直接缩小
posting 集合，所以延迟下降一个数量级，质量不降。

### RRF 与同类项目

- 等权/加权 RRF 融合 baseline 与 jieba 排名，最优也只有 0.8004/0.7160，
  低于 jieba dual 单路的 0.7995/0.7183（nDCG 更低）。词法+词法没有互补信号。
- `chat-memory-mcp` 用 jieba 词 + 词内 bigram + 隐式 AND；在 T2 长查询上复现
  AND 计划，Recall@10 只有 0.07，确认它只适合短对话查询。
- 同类项目里的 RRF 主要用于 BM25 + 向量两路；单路延迟可以并行掩盖，但需要
  向量索引和 embedding，违背默认单二进制约束，仍列 P2。

**结论：** `maxdf=0.05` 是延迟/R 的甜点，`0.10` 是 nDCG 的甜点。两者都不需要
词典分词；默认路线在查询侧加高 DF 过滤，写入侧可继续异步化。生产实现需要一份
term DF 来源（`fts5vocab` 缓存或随索引维护的 `term_df` 表）。

## 9. 未验证事项

- [x] 已接入 T2Retrieval 中文检索集，20k 段落 + 2k 查询完成 baseline / jieba /
      DF 过滤 / RRF / AND 对照；全量 118k 只做了单轮尝试，未作为常规基线。
- [ ] 高 DF 过滤尚未进 memvault 生产查询路径：需要 `fts5vocab` 缓存或
      `term_df` 表提供 DF 来源。
- [ ] Debian 只做了静态兼容性检查：Linux `.so` 最高需要 `GLIBC_2.34`，
      Debian 13 为 glibc 2.41；未在该机运行 benchmark。
- [ ] Windows DLL 静态 CRT 只验证了纯 Go/purego/cgo 加载，未做长时间压力测试。
- [ ] gengo 的 Linux 崩溃未向上游提交 issue；当前版本直接排除。
- [ ] 词表枚举 ID 尚未落成真实的 FTS/倒排索引，只做了体积估算。
