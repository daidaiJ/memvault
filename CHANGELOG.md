# Changelog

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
