package main

import (
	"fmt"
	"strings"
)

type baseDoc struct {
	Title string
	Body  string
	Tags  []string
}

type testDoc struct {
	ID     int
	BaseID int
	Title  string
	Body   string
	Tags   []string
}

type testQuery struct {
	Shape  string
	Text   string
	Labels []int
}

// baseDocs is a fixed, small memory corpus. It deliberately mixes Chinese
// prose with identifiers that stress tokenisation: C++, C#, CI/CD, Node.js,
// Qwen3-Embedding and JuiceFS.
var baseDocs = []baseDoc{
	{"网关灰度路由", "网关入站按域名分流，灰度期间缓存路径和直连上游同时保留，按请求头 x-canary 切换。", []string{"gateway", "routing"}},
	{"缓存层切换", "主服务读路径切到新的缓存层，旧层留作兜底，月底按命中率决定是否下线。", []string{"缓存", "读路径"}},
	{"FTS5 中文分词", "SQLite FTS5 用 unicode61 加中文二元组，长查询需要覆盖度分档和 phrase 加分。", []string{"sqlite", "分词"}},
	{"中文长查询召回", "自然语言长句不要整段 phrase，改成二元组 OR 加覆盖度门槛，再按 BM25 重排。", []string{"召回", "检索"}},
	{"归档治理", "夜间治理任务把过期短期记忆压缩归档，archive 表保留可追溯的 zstd blob。", []string{"归档", "治理"}},
	{"多租户隔离", "按分发的鉴权 key 做租户隔离，每条查询必须带 tenant where，否则会串数据。", []string{"鉴权", "多租户"}},
	{"监控指标", "MCP recall 的 p95 按阶段拆分 query、rerank、tag_counts，慢请求写结构化日志。", []string{"监控", "指标"}},
	{"备份恢复", "每日备份用 sqlite backup API 做一致性快照，保留七天，恢复演练每月一次。", []string{"备份", "恢复"}},
	{"向量检索", "向量 sidecar 只做可选项，用 RRF 和 BM25 融合，默认构建不引入外部服务。", []string{"向量", "RRF"}},
	{"发布流程", "发布用 tag 触发交叉编译，产出 amd64 和 arm64 裸二进制、sha256 与 tar.gz。", []string{"发布", "交叉编译"}},
	{"JuiceFS 挂载", "JuiceFS 挂载点给冷数据用，元数据走 Redis，读缓存按 1GiB 限制。", []string{"JuiceFS", "存储"}},
	{"Qwen3 Embedding", "Qwen3-Embedding 部署在 GPU 节点，批量 64 条，失败重试三次。", []string{"Qwen3-Embedding", "推理"}},
	{"C++ 扩展", "C++ 扩展通过 CGO 独立构建，默认纯 Go 二进制不链接 libstdc++。", []string{"C++", "CGO"}},
	{"C# 客户端", "C# 客户端用 HttpClient 调 MCP 端点，超时 30 秒，失败按指数退避。", []string{"C#", "客户端"}},
	{"CI/CD 流水线", "CI/CD 流水线先跑 smoke.sh，再跑中文评测，失败阻断发布。", []string{"CI/CD", "流水线"}},
	{"Node.js SDK", "Node.js SDK 的流式响应按 SSE 解析，断线后从 last-event-id 续传。", []string{"Node.js", "SDK"}},
	{"PostgreSQL 迁移", "PostgreSQL 迁移只保留只读副本，写入仍走 SQLite，按租户分批切换。", []string{"PostgreSQL", "迁移"}},
	{"Redis 队列", "Redis 队列用于异步归档任务，消费失败进入 dead letter，监控堆积深度。", []string{"Redis", "队列"}},
	{"gRPC 超时", "gRPC 调用设置 2 秒 deadline，重试只对幂等查询开启，避免放大写流量。", []string{"gRPC", "超时"}},
	{"冷热分层", "冷层正文先 zstd 压缩再落盘，热数据留在 SQLite，冷热分界按 tier 和最后使用时间。", []string{"冷热分层", "压缩"}},
	{"记忆冲突", "记忆 slot 用 host:example.os 判定冲突，新值生效时旧值置 superseded 并写 valid_to。", []string{"slot", "冲突"}},
	{"检索预算", "检索默认返回紧凑记录，正文按需再取，单次回答控制在 200 token 以内。", []string{"预算", "token"}},
	{"标签关系", "memory_tags 关系表支撑按标签过滤和计数，digest 按数据版本缓存。", []string{"标签", "digest"}},
	{"数据迁移", "migrate.sh 停服、备份到 /var/backups/memvault，再执行 -migrate 回填标签。", []string{"迁移", "运维"}},
	{"WAL 检查点", "WAL 自动检查点设为 8000 页，批量写入后手动 checkpoint，避免 p99 抖动。", []string{"WAL", "SQLite"}},
	{"查询计划", "count 和分页拆成两条语句，用 CROSS JOIN 固定 FTS 为外层，避免全表扫描。", []string{"查询计划", "分页"}},
	{"全角归一", "查询先做全角转半角和小写归一，标点作为边界，C++ 映射到 cpp。", []string{"归一化", "全角"}},
	{"繁简统一", "繁简映射作为可选开关，默认只做 NFKC，避免词典体积和误替换。", []string{"繁简", "NFKC"}},
	{"技术词展开", "JuiceFS 同时索引 juice 和 fs，Qwen3-Embedding 索引 qwen3 和 embedding。", []string{"技术词", "展开"}},
	{"写入吞吐", "批量导入每 500 条一个事务，关闭同步刷盘，导入后再建 FTS 索引。", []string{"写入", "批量"}},
	{"内存预算", "2C2G 生产机给 Go 堆 300MiB 上限，分词词典必须常驻且可共享。", []string{"内存", "预算"}},
	{"回滚方案", "新索引列上线前保留旧列，双写一周，回滚只切查询开关，不重建数据库。", []string{"回滚", "双写"}},
}

var paraphraseQueries = []struct {
	text string
	base int
}{
	{"怎么给网关做灰度分流", 0},
	{"旧缓存层什么时候下线", 1},
	{"SQLite 中文检索长句召回差怎么办", 2},
	{"长查询为什么不能整段 phrase", 3},
	{"过期记忆怎么压缩归档", 4},
	{"怎么避免多租户查询串数据", 5},
	{"慢查询各阶段耗时怎么观测", 6},
	{"SQLite 一致性备份怎么做", 7},
	{"向量检索怎么和关键词融合", 8},
	{"发布产物包含哪些平台", 9},
	{"冷数据用什么文件系统挂载", 10},
	{"批量推理失败怎么重试", 11},
	{"默认二进制能不能带 C++ 扩展", 12},
	{"C# 客户端超时和退避", 13},
	{"发布前流水线跑哪些检查", 14},
	{"Node.js 流式断线怎么续传", 15},
	{"从 SQLite 迁 PostgreSQL 怎么切", 16},
	{"异步归档任务失败去哪里", 17},
	{"gRPC 重试会不会放大写流量", 18},
	{"冷热数据怎么分界", 19},
	{"记忆冲突怎么标记旧值", 20},
	{"检索结果怎么控制 token 预算", 21},
	{"标签计数缓存什么时候失效", 22},
	{"Debian 升级怎么迁移数据", 23},
	{"WAL 检查点怎么避免 p99 抖动", 24},
	{"分页查询为什么会全表扫描", 25},
	{"全角查询怎么归一", 26},
	{"繁简转换默认开不开", 27},
	{"JuiceFS 为什么要拆成 juice 和 fs", 28},
	{"批量导入怎么提高写入吞吐", 29},
	{"2C2G 机器分词词典占多少内存", 30},
	{"新索引列怎么回滚", 31},
}

var shortQueries = []string{
	"网关", "缓存", "分词", "召回", "归档", "鉴权", "备份", "向量", "发布",
	"冷热", "标签", "全角", "回滚", "租户", "监控", "恢复", "压缩", "冲突",
}

var mixedQueries = []struct {
	text    string
	anchors []string
}{
	{"JuiceFS Redis", []string{"juicefs", "redis"}},
	{"Qwen3-Embedding GPU", []string{"qwen3-embedding", "gpu"}},
	{"C++ CGO", []string{"c++", "cgo"}},
	{"C# HttpClient", []string{"c#", "httpclient"}},
	{"CI/CD smoke.sh", []string{"ci/cd", "smoke.sh"}},
	{"Node.js SSE", []string{"node.js", "sse"}},
	{"PostgreSQL SQLite", []string{"postgresql", "sqlite"}},
	{"Redis dead letter", []string{"redis", "dead letter"}},
	{"gRPC deadline", []string{"grpc", "deadline"}},
	{"zstd blob", []string{"zstd", "blob"}},
	{"SQLite FTS5", []string{"sqlite", "fts5"}},
	{"MCP p95", []string{"mcp", "p95"}},
	{"WAL checkpoint", []string{"wal", "checkpoint"}},
	{"memory_tags digest", []string{"memory_tags", "digest"}},
	{"CROSS JOIN count", []string{"cross join", "count"}},
	{"NFKC 繁简", []string{"nfkc", "繁简"}},
	{"C++ libstdc++", []string{"c++", "libstdc++"}},
	{"SSE last-event-id", []string{"sse", "last-event-id"}},
}

func buildDocs(n int) []testDoc {
	if n <= 0 {
		n = len(baseDocs)
	}
	out := make([]testDoc, 0, n)
	for i := 0; i < n; i++ {
		b := baseDocs[i%len(baseDocs)]
		d := testDoc{ID: i + 1, BaseID: i % len(baseDocs), Title: b.Title, Body: b.Body, Tags: b.Tags}
		if i >= len(baseDocs) {
			d.Title = fmt.Sprintf("%s 副本%d", b.Title, i+1)
			d.Body = fmt.Sprintf("%s 编号 %d。", b.Body, i+1)
		}
		out = append(out, d)
	}
	return out
}

func idsForBases(docs []testDoc, bases ...int) []int {
	want := make(map[int]bool, len(bases))
	for _, b := range bases {
		want[b] = true
	}
	var out []int
	for _, d := range docs {
		if want[d.BaseID] {
			out = append(out, d.ID)
		}
	}
	return out
}

func queryLabels(docs []testDoc, anchors ...string) []int {
	var out []int
	for _, d := range docs {
		hay := normalizeText(d.Title + " " + d.Body + " " + strings.Join(d.Tags, " "))
		ok := true
		for _, a := range anchors {
			if !strings.Contains(hay, strings.ToLower(a)) {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, d.ID)
		}
	}
	return out
}

func buildQueries(docs []testDoc) []testQuery {
	out := make([]testQuery, 0, 100)
	for i, b := range baseDocs {
		out = append(out, testQuery{Shape: "title", Text: b.Title, Labels: idsForBases(docs, i)})
	}
	for _, p := range paraphraseQueries {
		out = append(out, testQuery{Shape: "paraphrase", Text: p.text, Labels: idsForBases(docs, p.base)})
	}
	for _, q := range shortQueries {
		out = append(out, testQuery{Shape: "short", Text: q, Labels: queryLabels(docs, q)})
	}
	for _, m := range mixedQueries {
		out = append(out, testQuery{Shape: "mixed", Text: m.text, Labels: queryLabels(docs, m.anchors...)})
	}
	return out
}
