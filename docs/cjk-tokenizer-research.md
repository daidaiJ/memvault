# 中文分词与 FTS5 优化调研

- 日期：2026-12-12
- 状态：调研完成，未改检索代码
- 关联交接：[`.handoff/cjk-bm25.md`](../.handoff/cjk-bm25.md)
- 调研对象：`leotyndale/chat-memory-mcp`、Go/Rust 分词实现、Rust FTS5 tokenizer 扩展

## 0. 结论

1. `chat-memory-mcp` 最值得借鉴的是“预分词影子列 + 词/二元组双粒度 + 双端同构 pipeline + 列权重”，这套做法在纯 Go、零 CGO 的前提下就能落地。
2. 它的查询语义（全部 Token 无条件 AND、排序去重）不适合 memvault 的长查询。P0 应做归一化、覆盖分层、phrase 加分。
3. 混合中英文的关键在脚本切分、技术 Token 保留与二次拆分、双端一致归一化；分词器只是其中一环。
4. 神经分词方案（HanLP/LTP/pkuseg）精度高但运行时重，适合离线评测与造词典，不进入默认单二进制。
5. 纯 Go 可选的 `gse` 资源代价高；`jieba-rs` 工程质量最好但需要 FFI；`gojieba` 是 CGO。默认构建继续用 bigram + 技术词展开。
6. Rust FTS5 扩展（`fts5-jieba`）设计完整，但默认 `lius` 纯 Go 驱动无法加载；它适合作为 P2 的可选 CGO 实验，或作为预分词列的设计蓝本。

## 1. chat-memory-mcp 拆解

仓库约 1.6k 行，核心在 `src/tokenize.rs` 与 `src/db.rs`。

### 1.1 值得借鉴的设计

| 设计 | 代码位置 | 价值 |
|---|---|---|
| 预分词影子列 | `src/db.rs:34-39`、`:132-136` | 写入时生成 `title_tokens/body_tokens`，FTS5 只用 `unicode61` 按空格切，不需要自定义 tokenizer、CGO 或扩展 |
| 词 + 词内 bigram 双粒度 | `src/tokenize.rs:12-33` | jieba 词提供精度，词内二元组兜底 OOV 和分词差异；英文/数字保持完整 Token |
| 写入/查询同一套分词 | `src/tokenize.rs:12-33`、`:41-52` | 双端同构，避免索引切法与查询切法不一致导致的空召回 |
| 标题/正文分列 + BM25 权重 | `src/db.rs:148-159` | `bm25(..., 3.0, 1.0)`，标题权重 3 倍 |
| 事务内删旧 FTS 行再插入 | `src/db.rs:90-95` | `conversation_id UNINDEXED` + 手动 delete/insert，逻辑简单，不依赖触发器 |
| 写入时存 preview | `src/db.rs:78-84` | 检索只读 180 字预览，不回表读全文 |

### 1.2 需要避开的点

1. **排序去重（`src/tokenize.rs:31-32`）**
   会丢掉词频和位置。FTS5 的 `bm25` 退化成“每个词是否出现”的二元信号，phrase 查询也失效。P0 要保留 phrase 加分，不能照搬。

2. **无条件 AND 全部 Token（`src/tokenize.rs:41-52`）**
   用同样的 jieba 逻辑复现查询：

   ```text
   如何优化中文分词在 FTS5 中的长查询召回率
   => "fts5" "中" "中文" "优化" "分词" "召回" "在" "如何" "查询" "率" "的" "长"
   ```

   查询要求 12 个 Token 全部出现，长自然语言查询很容易零召回。

3. **标点未过滤**
   tokenizer 会把 `？`、`，`、`/` 作为 Token 输出，`match_query` 又把这些标点加入必选集合。查询 `中文检索？` 会要求文档里也有 `？`。标点应作为边界，不进入索引和查询。

4. **缺少归一化与技术 Token 二次拆分**
   全角/半角、繁简、`JuiceFS`/`Qwen3-Embedding`/`CI/CD`/`C++`/`C#` 这类混合技术词，都没有专门处理。

## 2. memvault 当前查询构造的实测差距

用 `cjk.go` 的 `ftsQuery` 直接跑：

| 查询 | 当前输出 | 风险 |
|---|---|---|
| `如何优化中文分词在 FTS5 中的长查询召回率` | `"如何 何优 优化 化中 中文 文分 分词 词在" AND "fts5"* AND "中的 的长 长查 查询 询召 召回 回率"` | 两段都要整段连续出现，长句几乎不可能命中 |
| `C++` | 空查询 | 单字母被丢弃，直接 0 命中 |
| `C#` | 空查询 | 同上 |
| `CI/CD 流水线 巡检` | `"ci/cd"* AND "流水 水线" AND "巡检"` | 斜杠交给 FTS5 分词，语义不稳定 |
| `ＭｅｍＶａｕｌｔ 中文` | `"ｍｅｍｖａｕｌｔ"* AND "中文"` | 全角未归一，和 `memvault` 对不上 |
| `繁體中文 检索` | `"繁體 體中 中文" AND "检索"` | 繁简未统一，繁体查询和简体索引对不上 |

根因集中在三处：

- `cjkPhrase()` 对整段 CJK 做精确 phrase。
- `parseQuery()` 只按空白和脚本切分，没有内容词/覆盖度概念。
- 没有全角/繁简/技术词展开。

P0 的收益主要在这里，换分词器的收益排在后面。

## 3. 推荐设计：双粒度 + 混合语言 pipeline

### 3.1 归一化

索引和查询执行完全一致的预处理：

- 全角转半角、NFKC 兼容归一、英文小写。
- 纯标点作为边界丢弃；Token 内部的 `+ # . _ - /` 保留，交给技术词规则处理。
- 繁简统一先做可选开关；NFKC 不会把繁体转简体，需要单独的映射表。
- 否定/状态词全部保留：`不`、`未`、`没有`、`not`、`no`、`error`、`failed`。这些词决定语义反转，不能进停用词表。
- `的/了/啊` 这类助词保留在索引里；查询时只从“必选覆盖集合”里降权或移除，保留它们参与 phrase 加分。索引里删掉会破坏 phrase 位置。

### 3.2 脚本切分 + 双粒度展开

先按 Han / Latin+数字 / 标点切成 run：

- CJK run 走中文分词与 bigram。
- Latin run 走技术词规则。
- 跨脚本不生成 bigram。

技术词同时产出三种形态：

| 原词 | 完整 Token | 去分隔/归一形态 | 二次拆分 |
|---|---|---|---|
| `JuiceFS` | `juicefs` | `juicefs` | `juice`、`fs` |
| `Qwen3-Embedding` | `qwen3-embedding` | `qwen3embedding` | `qwen3`、`embedding` |
| `CI/CD` | `ci`、`cd`（相邻） | `cicd` | `ci`、`cd` |
| `C++` | `c++` | `cpp` | `c` 不作为主 Token |
| `C#` | `c#` | `csharp` | — |
| `Node.js` | `node.js` | `nodejs` | `node`、`js` |
| `GPT-4` | `gpt-4` | `gpt4` | `gpt`、`4` |
| `mem_vault` | `mem_vault` | `memvault` | `mem`、`vault` |

`JuiceFS` 同时索引 `juicefs`、`juice`、`fs`，用户搜 `juice` 或 `JuiceFS` 都能命中。`C++`/`C#` 要单独映射到 `cpp`/`csharp`，否则 FTS5 的 `unicode61` 会把它们削成 `c`，命中大量无关结果。

### 3.3 索引布局

推荐先做一版可回退的布局：

```text
mem_fts(
  title_tokens,   -- 有序、保留重复，用于 phrase 和 tf
  body_tokens,    -- 汉字词 + 词内 bigram + 完整英文/数字 Token
  tags_tokens,
  parts,          -- 英文驼峰/下划线/连字符二次拆分、可选 stem
  grams           -- 汉字 bigram，用于覆盖度兜底
)
```

关键点：

- `body_tokens` 保留顺序和重复，phrase 与 BM25 词频都靠它。
- `parts` 只放二次拆分和 stem，权重压低；它负责“搜 `juice` 命中 `JuiceFS`”。
- `grams` 只放汉字 bigram，负责长查询的覆盖度召回；它不参与 phrase。
- BM25 权重建议 `title 3.0 / body 1.0 / tags 10.0 / parts 0.5 / grams 0.3`，再用 Go 侧重排做档位。
- 如果实测 `body_tokens` 里的 bigram 已经够用，`grams` 可以合并掉，控制索引体积。

### 3.4 查询构造

对每个脚本 run 分别构造，再按 AND 组合；当整体零召回时降级为 OR/覆盖度查询。

- 短 CJK run（≤4 字）：整段 bigram phrase，例如 `"中文 文检 检索"`。
- 长 CJK run：`phrase OR (bigram1 OR bigram2 ...)`，取候选后在 Go 里算 bigram 覆盖率，按 100% / ≥75% / ≥50% 分档。
- Latin run：完整 Token 精确匹配 OR 前缀匹配 OR `parts` 组合。
- 混合查询：脚本 run 之间 AND；同一 run 内部允许覆盖度降级。
- 否定词保留为必选 Token，避免“搜 `not error` 返回一堆 `error`”。

示例：

```text
SQLite FTS5 中文检索
=> ("sqlite" OR "sqlite"*) AND ("fts5" OR "fts5"*)
   AND ("中文 文检 检索" OR ("中文" AND "检索"))

Qwen3-Embedding 部署
=> ("qwen3-embedding" OR "qwen3embedding" OR ("qwen3" AND "embedding"))
   AND "部署"
```

### 3.5 重排档位

在现有 tag 档位之外再加一层文本档位：

```text
tag 全覆盖 > 完整技术 Token 命中 > 全部 parts 命中
> CJK phrase 命中 > bigram 覆盖 ≥75% > ≥50%
```

档内继续用 BM25、时效、重要度、复用次数混合。这样 `JuiceFS` 精确命中不会被一堆 bigram 碎片压下去。

### 3.6 停用词策略

- 索引侧保留全部 Token，包括助词与否定词。
- 查询侧只过滤纯标点；长查询可把 `的/了/啊` 从必选覆盖集合移除，但保留它们参与 phrase 加分。
- `不/未/没有/not/no/error/failed` 永不进入停用词表。
- 英文不用通用停用词表；`not`、`no`、`error` 在记忆检索里是语义信号。

## 4. 分词实现对比

| 方案 | 形态/集成 | 维护 | 混合中英 | 资源与速度（本机探针） | 结论 |
|---|---|---|---|---|---|
| `jiebago`（Jieba Go） | 纯 Go，外部词典 | 最后提交 2020 | 基础可用 | 官方约 700KB/s 默认模式 | 维护停滞，不推荐 |
| `gse` | 纯 Go，可内嵌词典 | 活跃，2026-12 | 好，支持英文/数字/日文 | 二进制 36MB；默认词典约 132MiB 堆内存，`zh_s` 约 53MiB；加载 1.14s；本机约 3.6MB/s | 纯 Go 里最完整，但资源代价高；只适合可选构建 |
| `jieba-rs` | Rust，需 FFI/扩展 | 活跃，2026-12 | 很好，ASCII 连接符处理现代 | 词典 5.2MB，zstd 内嵌约 2–3MB；进程约 31MB；加载 110ms；本机约 112MB/s | 工程质量最好；Go 侧只能走 CGO/扩展 |
| `gojieba` | CGO 绑定 cppjieba | 活跃，2026-07 | 好 | 探针二进制 5.6MB；本机 MinGW 下 `NewJieba` 崩溃 | CGO/跨平台成本高；默认构建不采用 |
| `sego` | 纯 Go，外部词典 | 最后提交 2022 | 一般 | 官方约 9MB/s | 维护停滞，不推荐 |
| HanLP 2 / LTP 4 / pkuseg | Python/神经模型 | 活跃或半活跃 | 中文强，英文/代码弱 | 最小中文 ELECTRA 模型约 46MB，另需 PyTorch | 只适合离线评测/造词典 |
| `fts5-jieba` | Rust FTS5 tokenizer | 新项目，MIT | 很好，专为混合中英设计 | jieba-rs 0.7；设计完整 | P2 可选 CGO 实验，或作为设计蓝本 |

本机数字来自 Windows 11、Go 1.26.6、Rust 1.94 的临时探针，语料和实现细节不同，适合看数量级，不适合当正式 benchmark。

### 4.1 选择建议

- 默认构建继续用 bigram + 技术词展开，不引入词典分词器。当前瓶颈在查询构造，换分词器解决不了整段 phrase 的问题。
- 如果评测证明词典信号有价值，先试 `gse`，用 build tag 或外部词典隔离，重点看 36MB 二进制和 132MiB 堆内存能否接受。
- 如果接受 CGO，`jieba-rs`/Rust 扩展在混合中英和工程安全上优于 `gojieba`；`gojieba` 适合“只要最快接上 C++ jieba”的场景。
- 神经分词方案放在离线侧：用 HanLP/LTP 给评测集打银标、挖领域词，不进入运行时。

## 5. Rust FTS5 扩展可行性

### 5.1 `fts5-jieba` 的设计

- **脚本切分**：CJK run 才走 jieba，Latin run 单独处理，避免 `Café` 被拆碎（`src/segment.rs:56-70`）。
- **文档细切、查询粗切**：文档用 jieba Search 模式提高召回，查询用 Default 模式提高精度（`src/segment.rs:78-110`）。
- **英文 NFD + 小写 + Porter stem 共位**：`running` 索引 `running` 和 `run`，通过 `FTS5_TOKEN_COLOCATED` 共享位置（`src/segment.rs:113-164`）。
- **进程级引擎缓存**：jieba 词典构建约 600ms，FTS5 每个连接每张表都会 `xCreate`，所以引擎用 `OnceLock` 共享（`src/tokenizer.rs:23-31`）。
- **查询计划**：`"整段 phrase" OR ("词1" AND "词2" ...)`，兼顾邻近加分和散落召回（`src/rank.rs:38-66`）。
- **正确字节偏移**：保证 `snippet()`/`highlight()` 可用（`src/segment.rs:169-180`）。

README 里的关键警告：索引和查询必须使用同一个 tokenizer；扩展缺失时，程序可能“答错”而不是报错（`README.md:44-56`）。这对 memvault 这种长期存量的记忆库风险很高。

### 5.2 我们的集成现实

| 方式 | 默认 `lius` 纯 Go | CGO `mattn` | 说明 |
|---|---|---|---|
| 加载 `.so/.dll/.dylib` | 不可用 | 可用 | 需要 `sqlite_load_extension`，每个连接加载；扩展缺失/ABI 不匹配会直接坏查询 |
| Rust 静态库 + CGO 链接 | 不可用 | 可用 | 运行时最稳，但要为每个平台编译静态库，维护成本高 |
| 预分词影子列 | 可用 | 可用 | 当前的纯 Go 路线，推荐 |
| 纯 Go `gse` 分词后写列 | 可用 | 可用 | 可选构建，注意体积/内存 |

`liustack/sqlite` 是纯 Go 引擎，没有公开的 native extension 加载能力；`modernc` 也没有公开的自定义 tokenizer API；`mattn` 有 `LoadExtension`，但需要 CGO。默认发布是 `CGO_ENABLED=0 -tags lius`，所以 Rust 扩展进不了默认路线。

### 5.3 建议

- P0/P1 用预分词列复刻它的设计：脚本切分、技术词展开、双粒度列、phrase + AND 双路查询、进程级缓存。
- P2 再做 `fts5-jieba` 的 CGO spike：单独 build tag，单独 schema 版本，验证扩展加载、迁移、回滚、缺失扩展的行为。
- 准入门槛：默认构建不变；三平台扩展可加载；索引体积降 ≥20% 或 Recall@10 提升 ≥5%；p95 增幅 ≤10%；有明确的回滚路径。达不到就停留在预分词列。
- 自定义 tokenizer 里把词、bigram、parts 都塞进同一列时，位置/colocated 语义会直接影响 phrase 和 bm25；预分词多列更容易控制权重和回退，优先选多列。

## 6. 落地顺序与验收

1. **建评测集与基线**：覆盖 2–4 字关键词、8–20 字自然语言、混合中英、技术标识符、tag-only 五类；固定语料和查询版本，在 v0.1.3 上跑 Recall@10 / nDCG@10 / p95 / 索引体积。
2. **P0 查询侧**：归一化、脚本切分、技术词展开、phrase + AND 双路、覆盖度分档。先不改索引结构。
3. **P1 索引侧**：加 `body_tokens` / `parts`（或复用 `grams`），保留顺序和重复；跑迁移与回填，测索引体积和写入吞吐。
4. **P2 可选分词器**：`gse` build tag 对比；只在看得到收益时保留。
5. **P3 Rust 扩展 spike**：CGO 独立构建，验证后再决定是否进入发布矩阵。

验收门槛沿用交接卡：长查询 Recall@10 +10%、短关键词回退 ≤2%、混合查询 +10%、p95 增幅 ≤20%、索引体积增幅 ≤30%、写入吞吐下降 ≤10%、默认构建仍是纯 Go 单二进制。

## 7. 参考

- `chat-memory-mcp`：`src/tokenize.rs:12-33`、`:41-52`；`src/db.rs:34-39`、`:66-138`、`:148-159`。
- `fts5-jieba`：`src/segment.rs:56-180`、`src/tokenizer.rs:23-31`、`src/rank.rs:38-66`、`README.md:44-56`。
- `charabia`（Meilisearch）：`charabia/src/segmenter/chinese.rs:20-61`、`charabia/src/segmenter/mod.rs:56-90`、`charabia/src/segmenter/latin/mod.rs:14-26`；使用 jieba-rs 0.10.3，中文测试保留 `2025`/`Rust` 等混合 Token（`chinese.rs:343-346`）。
- `jieba-rs`：`jieba/src/unicode.rs:20-27` 定义 ASCII 连接符；`jieba/Cargo.toml` 默认词典 5.2MB、zstd 内嵌。
- `gse`：`README_zh.md` 说明默认中文词典约 132MiB 堆内存、`zh_s` 约 53MiB、`-tags ne` 关闭内嵌。

## 8. 未验证事项

- [ ] 中文/混合中英评测集与 v0.1.3 基线尚未建立。
- [ ] 分词器探针只在 Windows 本机跑过，未在 Linux 目标机复测。
- [ ] `gse` 的 36MB 二进制/132MiB 堆内存未在 memvault 实际进程中验证。
- [ ] `gojieba` 在本机 MinGW 下 `NewJieba` 崩溃，Linux 行为未验证。
- [ ] Rust FTS5 扩展未接入 memvault，未验证 `lius`/`mattn` 下的加载与迁移。
- [ ] 双粒度索引布局尚未落代码，索引体积/写入吞吐为待测。
