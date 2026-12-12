# T2Retrieval 20k 结果

数据与跑分口径见 [`../../datasets/README.md`](../../datasets/README.md)。
所有路线均为 `-doclimit 20000 -qlimit 2000 -repeat 1`，查询计划 `OR`，
BM25 权重 `3.0 / 1.0 / 0.3`（title/body/grams）。

`p50/p95` 为 1 次迭代的筛选值；`-df0` 两组为 3 次迭代。差异在 3–10 倍量级，
迭代次数不影响排序结论。`index_s` 只统计建索引，不含查询。

## 矩阵

| 配置 | Recall@10 | nDCG@10 | MRR | p50 ms | p95 ms | DB MB | index s |
|---|---:|---:|---:|---:|---:|---:|---:|
| baseline, df=0 | 0.7778 | 0.6851 | 0.6780 | 7.77 | 23.76 | 270.6 | 65.7 |
| baseline, df=0.05 | **0.7822** | **0.6882** | 0.6792 | **2.49** | **5.99** | 270.6 | 64.9 |
| jieba dual, df=0 | 0.7995 | 0.7183 | 0.7155 | 41.24 | 110.87 | 336.5 | 77.7 |
| jieba dual, df=0.03 | 0.7968 | 0.7070 | 0.7001 | 2.80 | 6.23 | 336.5 | 79.3 |
| jieba dual, df=0.05 | **0.8062** | 0.7164 | 0.7099 | 4.13 | 9.06 | 336.5 | 79.5 |
| jieba dual, df=0.10 | 0.8042 | **0.7212** | **0.7178** | 7.17 | 16.97 | 336.5 | 81.5 |
| jieba dual, df=0.20 | 0.8008 | 0.7193 | 0.7165 | 11.16 | 25.67 | 336.5 | 75.7 |
| jieba words, df=0 | 0.7786 | 0.6931 | 0.6902 | 32.60 | 86.63 | 89.0 | 26.2 |
| jieba wordgrams, df=0.10 | 0.7866 | 0.6937 | 0.6853 | 5.46 | 13.36 | 193.2 | 46.7 |

## 按查询形态

| 配置 | 形态 | n | Recall@10 | nDCG@10 |
|---|---|---:|---:|---:|
| baseline df=0.05 | short | 139 | 0.7932 | 0.6586 |
| baseline df=0.05 | medium | 1290 | 0.7728 | 0.6880 |
| baseline df=0.05 | long | 424 | 0.8013 | 0.6916 |
| baseline df=0.05 | mixed-medium | 87 | 0.8103 | 0.7286 |
| jieba dual df=0.05 | short | 139 | 0.8124 | 0.7004 |
| jieba dual df=0.05 | medium | 1290 | 0.7975 | 0.7210 |
| jieba dual df=0.05 | long | 424 | 0.8367 | 0.7172 |
| jieba dual df=0.05 | mixed-medium | 87 | 0.7759 | 0.6923 |

混合技术查询（`mixed-medium`）jieba 相对 baseline 回退 3.4pp Recall，这是
memvault 的技术词场景，不能忽略。

## pprof：查询热点

`jieba dual, df=0, 500 queries` 的 CPU profile：

```text
79.84% cum  _fts5Bm25Function
36.95% cum  _fts5CacheInstArray
13.77% flat _fts5CacheInstArray
 8.96% cum  _sqlite3Fts5PoslistNext64
 6.73% cum  _sqlite3BtreeTableMoveto
```

热点在 FTS5 BM25 对公共词的 posting 扫描，不在分词器或 FFI。砍掉高 DF 查询词
直接缩小 posting 集合，因此 `df=0.05` 把 p50 从 41.2ms 压到 4.1ms，同时质量
不降。

## RRF

用同一批 2k query 的 top-50 排名做离线融合，`k=60`，权重从 0.1 扫到 0.9：

| 融合 | 最佳权重 | Recall@10 | nDCG@10 |
|---|---|---:|---:|
| baseline + jieba dual | 0.9（偏向 jieba） | 0.8004 | 0.7160 |
| baseline + jieba words | 0.6 | 0.7851 | 0.7021 |

任何权重都没有超过 jieba dual 单路的 0.7995 / 0.7183；词法+词法的 RRF 不产生
互补信号，反而多一路检索开销。

## chat-memory-mcp 对照

其 `tokens()` 是 jieba 词 + 词内 CJK bigram，排序去重；`match_query()` 把每个
token 加引号后用空格连接，FTS5 里等价于隐式 AND。

在本测试集上复现该查询计划（jieba dual，df=0.1，3k 段/200 查询）：

| 计划 | p50 | Recall@10 |
|---|---:|---:|
| OR + df=0.1 | 7.17 ms | 0.8042 |
| AND + df=0.1 | 0.14 ms | 0.0700 |

隐式 AND 适合其短对话查询，不适合 T2 的长自然语言问句。可迁移的是“词 + 词内
bigram”的索引形态，而不是 AND 查询。
