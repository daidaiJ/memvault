# Changelog

## v0.1.4-tokenizer-preview.1 — 2026-12-12

预发布：可选 jieba 查询分词与可调 BM25 权重，默认 bigram 行为不变。

- 新增 `jiebapurego` 构建，`MV_TOKENIZER=jieba` 启用；库缺失时回退 bigram
- `MV_BM25_TITLE` / `MV_BM25_BODY` / `MV_BM25_TAGS` / `MV_BM25_GRAMS`
  覆盖 FTS5 权重
- 提供 win/linux amd64 预览包与独立 jieba FFI 包
- 默认路径不加载动态库，旧库无需迁移

## v0.1.3 — 2026-12-12

内核热路径与可观测性。20k 语料、同机 cgo、持久连接下，MCP 固定开销从每次
34-67ms 降到 1-5ms，关键词检索保持 4-8ms；详见 [BENCHMARKS.md](BENCHMARKS.md)。

- **标签摘要缓存**：`TagDigest` 按 `dataVersion` 缓存整份标签摘要，冷 miss 用
  single-flight 合并并发请求；结构写入才失效，`last_used_at` 的批量 touch 不失效。
  v0.1.2 每次 MCP 请求都重扫全租户标签来拼 `initialize` 说明，这是 30ms 固定开销的来源。
  实测 `initialize` 热路径 34.6ms → 1.0ms，`scope=tags` 66.9ms → 1.0ms（冷扫描仍为 63ms）。
- **画像直读**：`profile` 改为按 `kind` 一次取列，配合 `mem_profile` 部分索引
  `(kind, importance desc, last_used_at desc, created_at desc) where status='active'`，
  去掉每条记忆一次 `Get` 的 24 次往返；库内 p50 从 12ms/kind 降到 <0.1ms，MCP 35.2ms → 1.6ms。
- **标签关系表**：新增 `memory_tags(memory_id, tag)` 与 `(tag, memory_id)` 索引，
  标签过滤、`tag_counts` 和摘要都走关系表；取代和软删保留标签，查询按 `status` 过滤，
  硬删/归档才清理。标签列表 p50 21.2ms → 9.7ms，标签计数 12ms → 4.2ms。
- **count/select 保持两条语句**：尝试用 `count(*) over ()` 合并时，SQLite 3.46 在 20k 行上
  把计划改成按状态索引逐行重扫 FTS，页面从 6ms 退化到 1.7s；改为两条语句并用
  `CROSS JOIN` 固定 FTS 为外循环，恢复 4ms 并稳定 p99。多一次本地往返比坏计划便宜。
- **响应预算**：检索页按排名顺序装入，跳过超预算的条目，至少保留第一条完整返回；
  新增 `budget_used` / `budget_limit`，不做句子中间截断。
- **分页顺序**：先对候选重排再切 `offset`。此前先按 bm25 切窗口再重排，第二页可能重复第一页的行；
  现在三页测试无交集。单页候选工作集上限 1000 行，深翻页仍提示改用标签或缩小时间窗。
- **指标**：新增进程内 Prometheus 指标与回环 `/v1/metrics`，覆盖操作耗时/结局、
  检索相位、标签摘要缓存命中、`via` 分布、结果/候选数、截断与零结果、HTTP 路由/状态类、
  租户打开/回收/重开、连接池等待、堆/协程/启动时间。标签只取固定枚举，查询词、租户名和标签值不入标签。
- **MCP annotations**：`mem_recall` 只读，`mem_forget` 标记为可破坏，`mem_save` 幂等，
  全部 `openWorldHint=false`；工具调用也进入操作耗时指标。
- **迁移**：schema 变更和 `memory_tags` 回填是增量的，首次打开租户时自动完成；
  新增 `-migrate` 一次性打开全部租户并重建关系表，`maint?op=tags` 可幂等重建。
  仓库新增 `migrate.sh`：停服务、备份、按服务用户迁移、重启。

## v0.1.2 — 2026-12-11

- `/mcp` 改用官方 Go MCP SDK 的 Streamable HTTP 传输（stateless + JSON 响应），请求先绑定租户再交给 SDK；`GET /mcp` 从未处理的 400 `bad json` 变为 405，不再打断 agentgateway 的聚合 SSE 流。
- SDK 要求 POST 带 `Content-Type: application/json`，缺省或表单编码返回 415；`smoke.sh` 的 MCP 请求已统一补上该头。
- 原有三个工具、租户隔离、标签回顾与 HTTP 运维面保持不变。

## v0.1.1 — 2026-12-10

- `initialize` 的 instructions 附带该租户当前有效记忆的常用标签与条数（最多 12 个），新会话首次连接即可看到之前的标签习惯。
- `mem_recall` 新增 `scope=tags`：按条数排序返回标签清单，含 `count` 与 `last_used_at`，默认 20 个、上限 100。
- `mem_recall` 与 `/v1/search` 按 `tags` 过滤时返回 `tag_counts`，给出每个请求标签当前的有效条数，不受分页与其他过滤影响。
- `smoke.sh` 增加标签回顾、标签清单、按标签查询计数与租户隔离断言；RSS 检查在无 `/proc` 的平台跳过。

## v0.1.0 — 2026-12-09

- 首个公开版本：三个 MCP 工具、按 key 分租户、SQLite FTS5、标签加权、时间线与 delta、归档与导出。
