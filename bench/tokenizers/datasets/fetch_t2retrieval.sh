#!/usr/bin/env bash
set -euo pipefail

# Downloads the MTEB mirror of T2Retrieval from ModelScope and converts the
# parquet files to the corpus.jsonl / queries.jsonl shape used by the harness.
#
# Usage: ./fetch_t2retrieval.sh [output-dir]

root="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
out="${1:-$root/data/t2retrieval}"
raw="$out/raw"
base="https://modelscope.cn/datasets/MTEB/T2Retrieval/resolve/master"

mkdir -p "$raw"

fetch() {
  local src="$1" dst="$2"
  if [ -s "$dst" ]; then
    echo "skip $dst"
    return
  fi
  echo "fetch $src"
  curl -fL --retry 5 --retry-all-errors --retry-delay 2 \
    "$base/$src" -o "$dst.part"
  mv "$dst.part" "$dst"
}

fetch corpus/dev-00000-of-00001.parquet "$raw/corpus_dev-00000-of-00001.parquet"
fetch queries/dev-00000-of-00001.parquet "$raw/queries_dev-00000-of-00001.parquet"
fetch data/dev-00000-of-00001.parquet "$raw/data_dev-00000-of-00001.parquet"

(cd "$root/t2convert" && go run . -raw "$raw" -out "$out")

ls -lh "$out/corpus.jsonl" "$out/queries.jsonl"
