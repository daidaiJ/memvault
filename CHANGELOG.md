# Changelog

## v0.1.1 — 2026-12-10

- `initialize` 的 instructions 附带该租户当前有效记忆的常用标签与条数（最多 12 个），新会话首次连接即可看到之前的标签习惯。
- `mem_recall` 新增 `scope=tags`：按条数排序返回标签清单，含 `count` 与 `last_used_at`，默认 20 个、上限 100。
- `mem_recall` 与 `/v1/search` 按 `tags` 过滤时返回 `tag_counts`，给出每个请求标签当前的有效条数，不受分页与其他过滤影响。
- `smoke.sh` 增加标签回顾、标签清单、按标签查询计数与租户隔离断言；RSS 检查在无 `/proc` 的平台跳过。

## v0.1.0 — 2026-12-09

- 首个公开版本：三个 MCP 工具、按 key 分租户、SQLite FTS5、标签加权、时间线与 delta、归档与导出。
