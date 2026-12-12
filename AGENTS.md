# memvault — Agent 入口

Go 单二进制多租户记忆服务，MCP 三工具（`mem_save` / `mem_recall` / `mem_forget`），
每租户一个 SQLite 文件。

## 项目约束

- **不在 Debian 生产机跑 benchmark/压测**：该机 2C2G，资源有限。性能测试只在本地 Windows/WSL 进行；Debian 仅做功能 smoke、动态链接与 ABI 兼容性检查。
- 默认发布保持纯 Go 单二进制；CGO/FFI/第三方动态库只作为可选构建或预研对比，不进入默认路径。

## 🔄 Handoff 摘要

### 下个版本预研：中文 BM25 精准度与成本 — active（分词/FFI bake-off 完成）

- **当前状态：** 分词器/FFI bake-off 与 T2Retrieval 中文验证完成；默认路线保持纯 Go bigram + 技术词展开 + 高 DF 查询词过滤（`maxdf=0.05`）。已发布预发布版 `v0.1.4-tokenizer-preview.1`：可选 jieba 查询分词 + 可调 BM25 权重，含 win/linux amd64；不设 `MV_TOKENIZER` 时仍走 bigram。
- **关键证据：** T2Retrieval 20k 段落/2k 查询：baseline df0 为 R 0.778 / nDCG 0.685 / p50 7.77ms，df0.05 为 0.782 / 0.688 / 2.49ms；jieba dual df0.05 为 0.806 / 0.716 / 4.13ms，混合技术查询回退 3.4pp；RRF 不增益，隐式 AND Recall 仅 0.07；FFI 调用 cgo 37ns / goffi 124ns / jffi 188ns / purego 333ns，gengo Linux SIGSEGV 排除。
- **验收标准：** 长查询与混合中英 Recall@10 +10%、p95 增幅 ≤20%、索引体积增幅 ≤30%、默认纯 Go 单二进制。
- **详情指针：** [`.handoff/cjk-bm25.md`](.handoff/cjk-bm25.md)、[`docs/tokenizer-bakeoff.md`](docs/tokenizer-bakeoff.md)、[`docs/cjk-tokenizer-research.md`](docs/cjk-tokenizer-research.md)

### 未验证事项

- [ ] 高 DF 过滤尚未进 memvault 生产查询路径；需要 `fts5vocab` 缓存或 `term_df` 表提供 DF 来源。
- [ ] T2Retrieval 全量 118k 只做过单轮尝试，未作为常规基线；发布前如需全量数字再跑一次。
- [x] 预发布版已上传：`v0.1.4-tokenizer-preview.1`，含 win/linux amd64 预览二进制、分词库与独立 FFI 包。
- [ ] 预览版的查询侧 jieba 尚未在 T2Retrieval 上做与索引侧 jieba 同口径的对比。
