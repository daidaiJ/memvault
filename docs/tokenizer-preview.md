# 分词预览版（tokenizer preview）

这是一个可选的 memvault 构建，带 jieba 查询分词和可调 BM25 权重。
**默认行为与 v0.1.3 相同**：不设置 `MV_TOKENIZER` 时仍走纯 Go bigram，
Debian 生产环境不需要改任何配置。

发布页：<https://github.com/daidaiJ/memvault/releases/tag/v0.1.4-tokenizer-preview.1>
（预发布，含 linux/windows amd64 二进制与分词库）。

## 启用

```bash
# 默认：bigram，不加载动态库
memvault -dir /var/lib/memvault

# 可选：jieba 查询分词
MV_TOKENIZER=jieba \
MV_JIEBA_LIB=/opt/memvault/libmv_jieba_ffi.so \
memvault -dir /var/lib/memvault
```

库文件放在二进制同目录时可以不设 `MV_JIEBA_LIB`：

```text
memvault
libmv_jieba_ffi.so     # Linux
mv_jieba_ffi.dll       # Windows
```

查询分词的粒度为 jieba 词；每个词仍会在 bigram 列上做 phrase 匹配，
再与原始整段 phrase 做 OR。索引格式没有变化，旧库可以直接打开，不需要
`-migrate`。

## BM25 权重

四个环境变量覆盖 `bm25(mem_fts, title, body, tags, grams)`：

| 变量 | 默认 |
|---|---:|
| `MV_BM25_TITLE` | 3.0 |
| `MV_BM25_BODY` | 1.0 |
| `MV_BM25_TAGS` | 10.0 |
| `MV_BM25_GRAMS` | 0.5 |

非法值或负数会回退到默认值。权重是进程级配置，改完重启生效。

## 测试集结论

T2Retrieval 20k 段落 / 2k 查询（详见 `docs/tokenizer-bakeoff.md`）：

| 配置 | Recall@10 | nDCG@10 | p50 | p95 |
|---|---:|---:|---:|---:|
| bigram，无 DF 过滤 | 0.778 | 0.685 | 7.77 ms | 23.76 ms |
| bigram，DF 0.05 | **0.782** | **0.688** | **2.49 ms** | **5.99 ms** |
| jieba dual，DF 0.05 | **0.806** | **0.716** | 4.13 ms | 9.06 ms |

预览版只带查询侧 jieba，没有带 DF 过滤（生产需要额外的 DF 来源）。
在长查询上它能把整段 phrase 拆成词级 OR，减少漏召回；混合技术查询可能
回退，建议先用 `MV_BM25_GRAMS` 和 `MV_BM25_TAGS` 调一版权重再评估。

## 冒烟结果

- Linux amd64：`smoke.sh` ALL GREEN，日志确认 `jieba query tokenizer enabled`。
- Windows amd64：`smoke.sh` ALL GREEN。
- 同一库、同一长查询“中文长查询召回”：默认 bigram 0 命中，预览版 1 命中。

## 限制

- 这是预发布构建，不进入默认发布路径；Debian 默认继续用 bigram 版本。
- 查询分词依赖 `libmv_jieba_ffi.so` / `mv_jieba_ffi.dll`，缺失时自动回退
  bigram 并在 stderr 打一次警告。
- 索引侧仍是 bigram；词典分词只影响查询构造，不会改变已有库文件。
- 预览版没有实现按语料 DF 裁剪公共词，这部分仍在评测阶段。
