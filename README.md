# memvault

跨会话长期记忆服务，按鉴权 key 分租户。单文件 SQLite，无嵌入模型、无排序模型、无外部服务。
写入即返回 id，检索返回紧凑记录，中文靠二元组补强，时间线是一等公民。

```
保存一句结论  → 20-30 token 的确认
检索六条记忆 → 约 150 token
常驻内存     → 15-20 MB
单条写延迟   → 0.2 ms
检索延迟     → 5-10 ms（2 万条/租户）
```

## 特性

- **多租户物理隔离**：一个 key 一个 SQLite 文件，不靠 `where tenant_id=` 保证正确性。
- **懒初始化 + 空闲回收**：首次请求才建分片，30 分钟无访问关闭连接，内存只跟活跃用户数有关。
- **中文可检索**：写入时生成汉字二元组索引，两字、三字、四字词都能命中，不需要分词词典或 ICU。
- **可选分词预览**：另发 `jiebapurego` 构建，查询侧可切 jieba 词级 OR；默认不启用、不加载动态库，
  索引仍是 bigram，旧库无需迁移。见 [docs/tokenizer-preview.md](docs/tokenizer-preview.md)。
- **标签优先**：标签是调用方自己选的助记词，检索时标签命中的权重高于正文命中，返回里的 `via` 说明命中来源。
- **标签可回顾**：`initialize` 附带该租户当前有效记忆的常用标签与条数，新会话开口就能看见之前的分类习惯；
  `mem_recall` 传 `scope=tags` 取完整清单，按 `tags` 过滤时返回里的 `tag_counts` 给出每个标签的当前条数。
- **时间线**：`created_at` / `occurred_at` / `valid_from`-`valid_to` / `last_used_at` 四条轴，
  支持时间窗检索、按天/周分桶的 delta 汇总。
- **分类与分层**：`pref` / `fact` / `event` / `task` / `proc` 五类；`core` / `long` / `short` / `ephemeral` 四层，各带保留策略。
- **治理**：正文去重、同 slot 自动取代、合并、TTL 归档到 zstd 压缩冷层、`vacuum into` 回收空间、全程审计。
- **可观测**：操作、检索相位、缓存命中、HTTP 与连接池都有 Prometheus 指标；`/v1/metrics` 只监听回环，不把查询词或标签做成高基数标签。
- **对 agent 友好**：MCP 只暴露三个记忆工具，`initialize` 返回使用说明，工具描述直接写明长度上限与标签用法，裸连也能用对；
  工具带 MCP annotations（recall 只读、forget 可破坏、save 幂等），客户端不必解析描述就能判断风险。

## 快速开始

```sh
go build -trimpath -o memvault .          # 默认驱动，纯 Go
./memvault -dir ./data -add-tenant me:$(openssl rand -hex 16)
./memvault -dir ./data -addr 127.0.0.1:8342
```

可选的 jieba 查询分词预览构建（默认行为仍是 bigram）：

```sh
CGO_ENABLED=0 go build -tags lius,jiebapurego -trimpath -o memvault-preview .
```

```sh
curl -s localhost:8342/v1/memory -H "Authorization: Bearer <key>" -d '{
  "kind":"fact","subject":"svc","slot":"svc.example.port",
  "title":"服务端口","body":"监听 127.0.0.1:8342",
  "tags":["记忆","端口"],"importance":5
}'

curl -s "localhost:8342/v1/search?q=端口&limit=3" -H "Authorization: Bearer <key>"
```

## 接口

| 方法 | 路径 | 说明 |
|---|---|---|
| POST | `/v1/memory` | 写一条。返回 id；正文完全相同会折叠 |
| GET | `/v1/memory/{id}` | 取全文 |
| PATCH | `/v1/memory` | 局部更新 |
| DELETE | `/v1/memory` | `{"ids":[...],"hard":false}` |
| GET | `/v1/search` | `q`、`kind`、`tier`、`tag`、`since`、`until`、`axis`、`limit`、`offset` |
| GET | `/v1/timeline` | `from`、`to`、`axis`、`kind`、`limit` |
| GET | `/v1/delta` | `since`、`until`、`bucket=day\|hour\|week` |
| GET | `/v1/profile` | 常驻画像 |
| POST | `/v1/merge` | 合并多条 |
| POST | `/v1/archive` | 归档到冷层 |
| GET | `/v1/export` | zstd 压缩的 JSONL 快照 |
| GET | `/v1/daily` | 本租户最近 2 天计数 |
| GET | `/v1/maint?op=` | `expire` / `optimize` / `checkpoint` / `vacuum` / `dedupe` / `tags` |
| GET | `/v1/metrics` | Prometheus 文本指标，仅回环 |
| POST | `/mcp` | MCP：`initialize`、`tools/list`、`tools/call` |

时间参数接受 unix 秒、`2026-12-01`、RFC3339、`now`、`-7d`、`-2w`、`24h`。

`tag` 是前置过滤：只在带这些标签的条目里检索，多个 `tag` 取交集，按整词匹配（`归档策略` 不会命中 `归档`）。
检索命中本身也分档，标签覆盖查询词的结果排在正文命中的结果之前。
响应里的 `tag_counts` 列出每个请求标签当前的有效条数，不受 `q`、分页与其他过滤影响。

## MCP 工具面

只给 agent 三个记忆工具，运维动作留在 HTTP 面：

| 工具 | 覆盖的能力 |
|---|---|
| `mem_save` | 写入、去重、同 slot 取代、`supersedes` 合并多条 |
| `mem_recall` | 关键词检索、`ids` 取全文、`since`/`until` 时间线、`bucket` 的 delta 汇总、`scope=profile` 常驻画像、`scope=tags` 历史标签清单；`tags` 前置过滤并返回 `tag_counts`，`offset`/`limit` 分页 |
| `mem_forget` | 软删除，`hard=true` 物理删除 |

统计、归档、索引合并、导出走 `/v1/stats`、`/v1/maint`、`/v1/export`。这些是运维动作，
由定时器和运维人员触发，不该出现在调用方模型的工具表里：多一个能触发导出的工具，
就多一份误用与提权的风险，也白白占着每次请求都要付的 schema token。

一页默认 6 条、上限 20 条，整页另有约 3.5 KB 的硬预算；超出会少给几条并标 `truncated`，
返回里的 `budget_used` / `budget_limit` 让调用方看到这一页离上限还有多远。
`scope=tags` 默认 20 个标签、上限 100，`total` 是去重后的标签总数。
返回里的 `total` / `has_more` 告诉调用方还有多少，`hint` 在翻页时提示改用标签或缩小时间窗——
翻页是这类工具最常见的上下文浪费方式。

## 数据模型

| 表 | 作用 |
|---|---|
| `memories` | 活记忆 |
| `mem_fts` | FTS5 外部内容索引：title、body、tags、grams |
| `memory_tags` | 标签关系表，按 `(tag, memory_id)` 过滤和计数；取代/软删的行保留标签，查询按状态过滤 |
| `archived` | 冷层，zstd 压缩的整条 JSON |
| `events` | 治理审计 |
| `stats_daily` | 按天计数，保留 2 天 |
| `meta` | 迁移标记，例如 `tag_index=1` |

`kind` 与默认 `tier`：`pref`→`core`，`fact`→`long`，`event`/`task`→`short`，`proc`→`long`。
正文上限：`pref` 400、`event` 600、`fact`/`task` 800、`proc` 1200 字符。这条限制是刻意的：
记忆的价值在于短到能注入，而不是完整。

## 中文检索为什么这么做

`unicode61` 把连续汉字当成一个 token：`用户喜欢喝乌龙茶` 能整串命中，搜 `乌龙茶` 是 0 命中。
`trigram` 能做子串但要求至少 3 个字符，两字词漏召回。`ICU` 分词器在多数发行版的 SQLite 里没有编译进去。

所以写入时把汉字串拆成重叠二元组存进独立列（`乌龙茶` → `乌 龙 龙 茶`），查询时同样切分做短语匹配。
索引体积约翻倍，换来全部中文长度可查，且零依赖。标签也同时写进原始列和二元组列，
让 agent 给的标签能补上正文分词的缺口。

## 可选：jieba 查询分词（预览）

预发布版 `v0.1.4-tokenizer-preview.1` 提供带 jieba 的构建；不设置 `MV_TOKENIZER`
时仍走 bigram，Debian 默认部署不需要改配置。启用后只改查询构造：长中文串按
jieba 词切成多个 bigram phrase 做 OR，索引和旧库都不变，不需要 `-migrate`。

T2Retrieval 20k 段落验证：过滤后的 bigram Recall@10 0.782 / nDCG 0.685、
p50 2.49 ms；jieba dual 0.806 / 0.716、p50 4.13 ms。完整矩阵、权重调优和
RRF/AND 对照见 [docs/tokenizer-bakeoff.md](docs/tokenizer-bakeoff.md)，
安装与配置见 [docs/tokenizer-preview.md](docs/tokenizer-preview.md)。

## 排序

BM25 的列权重是 `title 3.0 / body 1.0 / tags 10.0 / grams 0.5`：`grams` 只是为了让不分词的中文可查，
权重压到正文之下；`tags` 给到正文的十倍，因为标签是调用方主动选的助记词，比正文里顺带出现的词更能代表这条记忆。
四个权重可用 `MV_BM25_TITLE` / `MV_BM25_BODY` / `MV_BM25_TAGS` / `MV_BM25_GRAMS` 覆盖，默认值不变。

重排时标签覆盖是分档而不是加分项：查询词被标签全覆盖的结果固定排在只有正文命中的结果之前，
档内再用 bm25、时效、重要度、复用次数排序。返回里的 `via` 是 `tag` / `tag+text` / `text` / `time`，
调用方不必重读正文就能判断这条为什么被召回。

## 驱动

三种构建，用标签切换：

```sh
CGO_ENABLED=0 go build -tags lius .              # github.com/liustack/sqlite，group commit，推荐
CGO_ENABLED=1 go build -tags sqlite_fts5 .       # mattn/go-sqlite3，需要 C 工具链
CGO_ENABLED=0 go build .                         # modernc.org/sqlite，纯 Go 兜底
```

三种驱动的 pragma 语法不同：`mattn` 用 `_journal_mode=WAL`、`_cache_size=` 这类参数，
`modernc`/`liustack` 用 `_pragma=name(value)`。每种驱动在自己的 `driver_*.go` 里提供
`dsnPragmas`，共用一份连接代码。DSN 写错不会报错，只会慢——`mattn` 会静默忽略不认识的参数，
于是数据库跑在 rollback journal 模式、2 MiB 页缓存、没有 busy timeout。

选型依据见 [BENCHMARKS.md](BENCHMARKS.md)。

## 部署

```sh
install -m 0755 memvault /usr/local/bin/memvault
install -m 0755 maint.sh /usr/local/bin/memvault-maint.sh
useradd --system --home /var/lib/memvault --shell /usr/sbin/nologin memvault
install -d -o memvault -g memvault /var/lib/memvault

memvault -dir /var/lib/memvault -add-tenant me:<key>

install -m 0644 memvault.service memvault-maint.service memvault-maint.timer /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now memvault memvault-maint.timer
```

从 v0.1.2 升级时，schema 变更和标签关系回填会在首次打开租户时自动完成；也可以停服务后用
`memvault -dir /var/lib/memvault -migrate` 一次性打开全部租户并重建关系表，再启动。
仓库里的 `migrate.sh` 把停服务、备份、迁移、启动串成一步。

服务默认只监听回环。对外由前置代理终止 TLS 并原样转发 `Authorization`；鉴权由本服务自己做。

## 接到已有网关

如果前面已经有 LLM 网关注册 MCP 上游，让网关注入调用者身份，而不是再分发一套 key：

```yaml
targets:
- name: memvault
  mcp:
    host: http://127.0.0.1:8342/mcp
```

网关把客户端身份写进 `X-Memvault-Tenant` 头。该头只在回环上被信任，
所以外部请求无法伪造；直连客户端仍然用自己的 key。

## 调优

| 参数 | 默认 | 说明 |
|---|---|---|
| `-cache-mb` | 16 | 每连接页缓存 |
| `-mmap-mb` | 64 | 内存映射读窗口，0 关闭 |
| `-candidates` | 6 | 重排前的 FTS 候选倍数 |
| `-markdown` | 关 | 额外写 Markdown 侧车（便于人工翻阅，写入会变慢） |
| `MV_TOKENIZER` | 空（bigram） | 设为 `jieba` 启用查询侧分词，仅预览构建生效 |
| `MV_JIEBA_LIB` | 二进制同目录 | jieba 动态库路径；缺失时回退 bigram |
| `MV_BM25_TITLE` 等 | 3 / 1 / 10 / 0.5 | FTS5 列权重，非法值回退默认 |

## 维护

`memvault-maint.timer` 每天跑一次：过 TTL 的进冷层、FTS 合并、WAL checkpoint、回收空闲页。
标签关系表损坏或手工改过 `memories.tags` 时，用 `/v1/maint?op=tags` 重建；它是幂等的。
`incremental_vacuum` 在 FTS5 外部内容表上不回收空间，必须用 `vacuum into`；替换文件后要删掉旧的
`-wal` / `-shm`，否则新库会挂上旧页。

## 可观测性

`/v1/metrics` 输出 Prometheus 文本格式，覆盖：

- 操作耗时与结局：`memvault_operation_duration_seconds`、`memvault_operation_total`；
- 检索相位：query / rerank / touch / tag_counts 的 `memvault_phase_duration_seconds`；
- 缓存：`memvault_digest_duration_seconds`、`memvault_digest_cache_total`（hit/miss/coalesced）；
- 检索质量代理：`memvault_search_via_total`、`memvault_search_results`、`memvault_search_candidates`、
  `memvault_search_truncated_total`、`memvault_search_zero_total`；
- HTTP 与资源：请求耗时、状态类、在途请求、租户打开数、连接池等待、堆/协程/启动时间。

标签值只来自固定枚举和路由模板，查询词、id、租户名和标签值不会进入标签，避免基数失控。

## 限制

- 单写者：SQLite 的写入串行，高并发写入靠驱动的 group commit 提升吞吐。
- 不做语义检索：靠标签、别名和精确关键词。需要向量检索时另外挂，不要塞进这条路径。
- 记忆是蒸馏结果，不适合当文档库。

## License

MIT
