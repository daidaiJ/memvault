# 中文检索评测集

## T2Retrieval

T2Retrieval 来自 T2Ranking / DuReader 段落检索，是 C-MTEB 的中文检索任务之一。
MTEB 在 Hugging Face 上重新发布了带 qrels 的版本；本目录的脚本从 ModelScope
镜像下载同一份数据，避开 Hugging Face 直连的 TLS 中断。

| 项 | 数值 |
|---|---:|
| 段落（corpus） | 118,605 |
| 查询（queries） | 22,812 |
| 相关性标注（qrels） | 118,932（平均每查询 5.21 条） |
| 许可证 | Apache-2.0 |

来源：

- 数据集卡片：<https://huggingface.co/datasets/mteb/T2Retrieval>
- 镜像：<https://modelscope.cn/datasets/MTEB/T2Retrieval>
- 论文：T2Ranking, <https://arxiv.org/abs/2304.03679>

### 下载与转换

```bash
cd bench/tokenizers/datasets
./fetch_t2retrieval.sh
```

默认写到 `datasets/data/t2retrieval/`（已 gitignore）。脚本先下载三个 parquet
文件，再用 `t2convert` 转成 harness 的 JSONL：

```text
corpus.jsonl   {"id":1,"title":"...","body":"..."}
queries.jsonl  {"id":1,"text":"...","labels":[12,34,...]}
```

原始 parquet 的 SHA256（ModelScope 镜像，2026-12-12）：

```text
8f0400530c6ba664e580e2ae7bb5ed41a908b8abc17c3b3934f42cc65992ac1e  corpus_dev-00000-of-00001.parquet
186b4d0a13cc4d8339eccfc6d465d1b2d4d1f6572defa8d39f3c8da3b66b0210  queries_dev-00000-of-00001.parquet
c4c6ffd715faf151e0832a26dfcf2d7ec1edc17d9620a9aa99e721cc2436d7d2  data_dev-00000-of-00001.parquet
```

### 跑分口径

全量 118k 段落建 FTS5 索引的临时库约 3GB，单轮超过 10 分钟，不适合反复对比。
仓库里的结果使用等距抽样：

```bash
./mvtok-linux-baseline -route baseline -variant grams \
  -dataset datasets/data/t2retrieval -doclimit 20000 -qlimit 2000 \
  -repeat 1 -iters 3 -maxdf 0.05
```

- `-doclimit 20000`：按固定步长抽取 20k 段落，并重映射 query 的 labels；
  正例全部落在样本外的 query 会被丢弃。
- `-qlimit 2000`：在剩余 query 上再等距抽取 2k 条。
- 20k 样本的库体积与延迟用于同口径相对比较，不代表 118k 全量的绝对值。

完整的 118k 全量结果只建议在内存充足的机器上跑一次，作为发布前基线。
