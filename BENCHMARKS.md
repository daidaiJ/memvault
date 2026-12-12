# Benchmarks

The driver, cache, index, ranking and storage sections below were measured on
one Linux VM: 6 vCPU, 11 GiB, virtual disk, Go 1.27, WAL, `synchronous=NORMAL`.
The production target is a 2 vCPU / 2 GiB VPS, which lands 2-3x slower on the
write path and roughly the same on reads. The v0.1.3 kernel section uses a
Windows host because it compares two binaries on the same machine; compare
within that section.

Reproduce with `memvault -dir /tmp/bench -bench` after building the variant you
want (see the build tags in the README).

## v0.1.3 kernel changes

Measured on Windows 11, cgo (mattn), Go 1.26.6, same 20k corpus (average ~150
characters, mixed Chinese/English), WAL, persistent local HTTP connections.
"Before" is a v0.1.2 binary built from the release tag; both versions served
the same database copy. The host differs from the Linux VM above, so compare
within this section.

| Path (p50) | v0.1.2 | v0.1.3 | Change |
|---|---:|---:|---:|
| MCP `initialize`, cold | 219.7 ms | 42.0 ms | -81% |
| MCP `initialize`, warm | 34.6 ms | 1.0 ms | -97% |
| MCP `tools/list` | 34.4 ms | 1.1 ms | -97% |
| MCP `mem_recall` `q=网关` | 38.0 ms | 5.2 ms | -86% |
| MCP `mem_recall` `scope=profile` | 35.2 ms | 1.6 ms | -95% |
| MCP `mem_recall` `scope=tags` | 66.9 ms | 1.0 ms | -98% |
| HTTP `/v1/search` | 4.4 ms | 4.3 ms | flat |
| HTTP `/v1/profile` | 1.5 ms | 0.8 ms | -43% |

The MCP numbers moved because v0.1.2 rebuilt the MCP server and rescanned every
memory's tags to build `initialize` instructions on **every** request. v0.1.3
caches the full tag digest by data version, coalesces concurrent misses, and
only invalidates on structural writes. The first `scope=tags` after a write
still pays one scan: 63 ms cold on 20k rows, then 0 ms warm.

Kernel microbench, v0.1.3, 100 iterations per shape:

| Shape | p50 | p95 | p99 |
|---|---:|---:|---:|
| English term | 4.4 ms | 10.2 ms | 13.9 ms |
| 2-char CJK | 4.0 ms | 7.2 ms | 10.0 ms |
| 4-char CJK | 8.1 ms | 9.4 ms | 14.3 ms |
| mixed CJK + Latin | 6.0 ms | 10.2 ms | 13.9 ms |
| tag-only listing | 9.7 ms | 13.1 ms | 16.4 ms |
| `scope=profile` | ~0.0 ms | 1.8 ms | 8.5 ms |
| tag counts | 4.2 ms | 5.9 ms | 12.2 ms |
| 8 workers × 100 searches | 10.6 ms | 18.8 ms | 43.2 ms (**695 rps**) |
| single save | 0.54 ms | 1.55 ms | 439 ms* |

\*The save p99 is a WAL checkpoint stall, not per-row work; p50 is unchanged.

Compared with the v0.1.2 measurements on the same host: tag-only listing fell
from 21.2 ms to 9.7 ms, tag counts from 12 ms to 4.2 ms, and profile from
12 ms/kind (24 `Get` round-trips per request) to under 0.1 ms. The tag relation
and profile index cost 1.4 MB on a 17.6 MB database with 35k tag rows (~8%).

One measurement changed the implementation: a single statement with
`count(*) over ()` looked attractive, but SQLite 3.46 planned it as a status
index scan that re-probed the FTS table once per active row. On 20k rows the
page took 1.7 s instead of 6 ms. Keeping count and page as two statements, with
`CROSS JOIN` forcing FTS first, restored 4 ms and made p99 predictable. The
extra round-trip is cheaper than a bad plan.

## Driver comparison

20,000 memories (average ~150 characters, mixed Chinese/English), then 100
searches per query shape, then 8 workers × 100 searches, then archive 2,000 rows.

| Metric | cgo (mattn) | modernc | liustack |
|---|---|---|---|
| Bulk insert, 20k rows | 118 s | 39.7 s | **32.2 s** |
| Single write p50 | 0.23 ms | 0.40 ms | **0.20 ms** |
| Concurrent search, 8 workers | 589 rps | 152 rps | **734 rps** |
| Concurrent p50 / p95 | 10.2 / 21.4 ms | 50.8 / 86.9 ms | **9.6 / 16.4 ms** |
| Search 2-char CJK p50 | 4.0 ms | 9.8 ms | 4.2 ms |
| Search 4-char CJK p50 | 8.3 ms | 20.5 ms | 8.7 ms |
| Search latin term p50 | **4.2 ms** | 10.3 ms | 4.5 ms |
| Tag-only listing p50 | **14.0 ms** | 31.4 ms | 16.5 ms |
| Archive 2,000 rows | 785 ms | 861 ms | **336 ms** |
| Go heap after the run | 15.9 MB | 16.1 MB | **14.8 MB** |

`liustack` wins on bulk insert and archive because it batches commits across
goroutines (group commit). `cgo` is close on reads and wins the tag-only listing,
but needs a C toolchain and a `sqlite_fts5` build tag. `modernc` is pure Go and
correct, but pays for the translation under contention: 152 rps against 734.

> An earlier run showed cgo at 1.6 rps and 4.9 s p50. That was not the driver.
> Two bugs stacked up: the DSN used the `_pragma=name(value)` form, which only
> modernc and liustack understand (mattn silently ignored it, leaving the
> database in rollback-journal mode with a 2 MiB cache and no busy timeout);
> and the search join let the planner drive from the status index, probing the
> FTS table once per active row. Fixing both brought cgo from 4.9 s to 2.5 ms
> p50 on the same data. Measure before blaming the toolchain.

## Cache and mmap sweep

Same corpus, liustack driver, 8 concurrent searchers.

| `-cache-mb` / `-mmap-mb` | rps | concurrent p50 | 4-char CJK p50 | heap |
|---|---|---|---|---|
| 2 / 0 | 519 | 14.2 ms | 9.1 ms | 11.3 MB |
| 4 / 16 | 536 | 14.0 ms | 9.6 ms | 11.2 MB |
| 8 / 64 | 710 | 10.2 ms | 9.5 ms | 11.2 MB |
| **16 / 64** | **965** | **7.4 ms** | **5.7 ms** | 14.5 MB |
| 16 / 256 | 902 | 8.2 ms | 5.8 ms | 11.1 MB |

16 MiB of page cache with a 64 MiB mmap window buys 36% throughput and 40% lower
search latency for ~3 MB of heap. A larger mmap window regresses.

Candidate multiplier before rerank:

| `-candidates` | rps | concurrent p50 | heap |
|---|---|---|---|
| 3 | 690 | 10.7 ms | 11.1 MB |
| 6 | 710 | 10.2 ms | 11.2 MB |
| 12 | 643 | 11.5 ms | 14.6 MB |

## Index size

20,000 rows, same corpus:

| Index | Database size | 2-char CJK | 4-char CJK |
|---|---|---|---|
| `unicode61` only | 2.84 MB | exact-string only | exact-string only |
| `unicode61` + bigram column | 5.78 MB | hit | hit |
| `trigram` | ~2x | **miss** | hit |

`unicode61` treats a whole Chinese run as one token, so a substring search returns
nothing. `trigram` fixes substrings but needs at least 3 characters, which excludes
the most common Chinese query length. The bigram column costs roughly one extra copy
of the text and makes every length searchable.

## Ranking weight

The bm25 column order is `title, body, tags, grams`, weighted
`3.0 / 1.0 / 10.0 / 0.5`. Tags carry ten times the weight of the body because they
are the caller's own mnemonics; `grams` sits below the body because it exists only
to make unsegmented Chinese searchable.

Weight alone is not enough: the rerank blends bm25 with recency, importance and
reuse count, and those can outvote a single tag hit. Tag coverage is therefore a
tier rather than a bonus — the body tier is capped at 0.45, full tag coverage adds
1.0, partial coverage 0.6. Any tag-covered row sorts above every body-only row.

| Query shape | Top hit `via` | p50 |
|---|---|---|
| term present in tags only | `tag` | 14.0–16.5 ms (listing order, no FTS pass) |
| term in tags and body | `tag` | 4.2–4.5 ms |
| term in body only | `text` | 4.2–8.7 ms |

The tag pre-filter is a separate path: it probes the padded tag string for whole
tokens, so `归档策略` does not match a filter for `归档`, and multiple tags
intersect rather than union.

## Storage reclaim

Archive 2,000 of 20,000 rows, then reclaim:

| Step | Size |
|---|---|
| Before | 19.7 MB |
| After delete | 21.1 MB |
| `incremental_vacuum` | 21.1 MB (no effect) |
| `vacuum into` | 12.0 MB |

`incremental_vacuum` does not reclaim pages belonging to the FTS5 external-content
tables. `vacuum into` does, at the cost of rewriting the file. After replacing the
file, the stale `-wal` and `-shm` must be removed.

## Compression

zstd on realistic memory text (mostly Chinese, mixed English identifiers):

| Level | Ratio |
|---|---|
| zstd -3 | 6.1 : 1 |
| zstd -9 | 6.4 : 1 |
| zstd -19 | 7.5 : 1 |
| gzip -6 | 6.4 : 1 |

Default is `SpeedDefault` (roughly -3), because the cold tier is written once and read
rarely; the extra 20% from -19 is not worth the CPU on a 2-core box.

## Resource footprint

| Scenario | RSS |
|---|---|
| Idle daemon, no tenant opened | 12.7 MB |
| Three tenants, 300 mixed requests | 18.6 MB |
| systemd `MemoryCurrent` after the same | 34.9 MB |

The gap between RSS and `MemoryCurrent` is page cache accounted to the cgroup. Idle
tenants are closed after 30 minutes, so the footprint tracks active users.
