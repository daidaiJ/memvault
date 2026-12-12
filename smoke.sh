#!/usr/bin/env bash
# End-to-end smoke test. Builds nothing; point BIN at a built binary.
#
#   CGO_ENABLED=0 go build -tags lius -o memvault .
#   BIN=./memvault ./smoke.sh
#
# Covers: auth, lazy shards, isolation, write caps, dedupe, slot supersede,
# CJK + mixed retrieval, tag weighting and tag pre-filter, paging and payload
# budget, timeline axes, delta buckets, merge via supersedes, archive/restore/
# vacuum, 2-day stats retention, export, and the three-tool MCP surface.
set -u
B=${BIN:-./memvault}
DIR=${DIR:-$(mktemp -d)}
PORT=${PORT:-18390}
BASE="http://127.0.0.1:$PORT"
FAILS=0

ok()  { printf 'PASS %s\n' "$1"; }
bad() { printf 'FAIL %s\n' "$1"; FAILS=$((FAILS + 1)); }
check() { if [ "$2" = "$3" ]; then ok "$1"; else bad "$1 (want $3, got $2)"; fi }

j() { python3 -c "import json,sys; d=json.load(sys.stdin); print($1)"; }
post() { curl -sS -H "Authorization: Bearer $1" --data-binary @- "$BASE$2"; }
get()  { curl -sS -H "Authorization: Bearer $1" "$BASE$2"; }
mcp()  { curl -sS -H "Authorization: Bearer $1" -H 'Content-Type: application/json' -X POST -d "$2" "$BASE/mcp"; }
code_of() { curl -sS -o /dev/null -w '%{http_code}' "$@"; }

rm -rf "$DIR"
"$B" -dir "$DIR" -add-tenant alice:k1 >/dev/null
"$B" -dir "$DIR" -add-tenant bob:k2:bob >/dev/null
"$B" -dir "$DIR" -addr "127.0.0.1:$PORT" >"$DIR/test.log" 2>&1 &
PID=$!
trap 'kill $PID 2>/dev/null; wait $PID 2>/dev/null' EXIT
sleep 1

echo "== auth"
check "no key is 401" "$(code_of "$BASE/v1/search?q=x")" "401"
check "bad key is 401" "$(code_of -H 'Authorization: Bearer nope' "$BASE/v1/search?q=x")" "401"
check "mcp without key is 401" "$(code_of -X POST -H 'Content-Type: application/json' -d '{}' "$BASE/mcp")" "401"

echo "== lazy shards"
[ ! -e "$DIR/tenants/bob.db" ] && ok "bob shard absent before use" || bad "bob shard created eagerly"
post k1 /v1/memory <<'EOF' >/dev/null
{"kind":"pref","body":"回答用中文，代码注释用英文","tags":["偏好","语言"],"importance":4}
EOF
[ -e "$DIR/tenants/alice.db" ] && ok "alice shard created on first write" || bad "alice shard missing"
[ ! -e "$DIR/tenants/bob.db" ] && ok "bob shard still lazy" || bad "bob shard created by alice traffic"

echo "== write path"
out=$(post k1 /v1/memory <<'EOF'
{"kind":"fact","subject":"example","slot":"service.port","title":"服务端口","body":"监听 127.0.0.1:8342","tags":["服务","端口"],"importance":5}
EOF
)
check "first save is not a duplicate" "$(echo "$out" | j 'd["duplicate"]')" "False"
PORT_ID=$(echo "$out" | j 'd["id"]')

out=$(post k1 /v1/memory <<'EOF'
{"kind":"fact","subject":"example","slot":"service.port","title":"服务端口","body":"监听 127.0.0.1:8342","tags":["服务"]}
EOF
)
check "identical body collapses" "$(echo "$out" | j 'd["duplicate"]')" "True"

big=$(python3 -c "print('{\"kind\":\"fact\",\"body\":\"' + '长'*900 + '\"}')")
out=$(printf '%s' "$big" | post k1 /v1/memory)
echo "$out" | grep -q "capped at 800" && ok "oversize body rejected" || bad "oversize body accepted: $out"

many=$(python3 -c "import json;print(json.dumps({'kind':'fact','body':'x','tags':[f't{i}' for i in range(13)]}))")
out=$(printf '%s' "$many" | post k1 /v1/memory)
echo "$out" | grep -q "too many tags" && ok "too many tags rejected" || bad "tag cap missing: $out"

out=$(post k1 /v1/memory <<'EOF'
{"kind":"fact","subject":"example","slot":"service.port","title":"服务端口","body":"监听 127.0.0.1:8342，新增归档目录","tags":["服务"]}
EOF
)
NEW_ID=$(echo "$out" | j 'd["id"]')
check "second value is a new row" "$(echo "$out" | j 'd["duplicate"]')" "False"

echo "== supersede"
out=$(get k1 "/v1/search?q=%E6%9C%8D%E5%8A%A1")
check "only the active value is listed" "$(echo "$out" | j 'len(d["hits"])')" "1"
check "active row is the new one" "$(echo "$out" | j 'd["hits"][0]["id"]')" "$NEW_ID"
out=$(get k1 "/v1/search?q=%E6%9C%8D%E5%8A%A1&status=superseded")
check "old row kept as superseded" "$(echo "$out" | j 'd["hits"][0]["status"]')" "superseded"
check "old row records valid_to" "$(echo "$out" | j 'd["hits"][0]["valid_to"] > 0')" "True"
check "tag counts ignore superseded rows" "$(get k1 "/v1/search?tag=%E7%AB%AF%E5%8F%A3" | j 'd["tag_counts"][0]["count"]')" "0"
check "superseded rows keep their tag filter" "$(get k1 "/v1/search?tag=%E6%9C%8D%E5%8A%A1&status=superseded" | j 'len(d["hits"])')" "1"

echo "== retrieval"
out=$(post k1 /v1/memory <<'EOF'
{"kind":"fact","title":"归档","body":"对象存储用于冷层，热数据留在 sqlite","tags":["归档","对象存储"]}
EOF
)
ARCH_ID=$(echo "$out" | j 'd["id"]')
check "4-char CJK hit" "$(get k1 "/v1/search?q=%E5%AF%B9%E8%B1%A1%E5%AD%98%E5%82%A8" | j 'len(d["hits"])')" "1"
check "2-char CJK finds the row" "$(get k1 "/v1/search?q=%E5%BD%92%E6%A1%A3" | j "1 if $ARCH_ID in [h['id'] for h in d['hits']] else 0")" "1"
check "latin hit" "$(get k1 "/v1/search?q=sqlite" | j 'len(d["hits"])')" "1"
check "mixed CJK+latin hit" "$(get k1 "/v1/search?q=sqlite%20%E5%BD%92%E6%A1%A3" | j 'len(d["hits"])')" "1"
check "tag filter hit" "$(get k1 "/v1/search?tag=%E5%AF%B9%E8%B1%A1%E5%AD%98%E5%82%A8" | j 'len(d["hits"])')" "1"
check "tag search reports the tag population" "$(get k1 "/v1/search?tag=%E5%AF%B9%E8%B1%A1%E5%AD%98%E5%82%A8" | j 'd["tag_counts"][0]["count"]')" "1"
check "unrelated query is empty" "$(get k1 "/v1/search?q=zzzznomatch" | j 'len(d["hits"])')" "0"

echo "== tag weighting"
# B matches the query only through its tags; A repeats the word in prose.
post k1 /v1/memory <<'EOF' >/dev/null
{"kind":"fact","title":"正文提到网关","body":"网关网关网关，这句话反复提到那个词，但标签是环境","tags":["环境"]}
EOF
post k1 /v1/memory <<'EOF' >/dev/null
{"kind":"fact","title":"路由表","body":"入站按域名分流","tags":["网关","路由"]}
EOF
out=$(get k1 "/v1/search?q=%E7%BD%91%E5%85%B3")
check "tag hit ranks first" "$(echo "$out" | j 'd["hits"][0]["via"]')" "tag"
check "tag hit outranks body hit" "$(echo "$out" | j 'd["hits"][0]["score"] > d["hits"][1]["score"]')" "True"
check "body-only hit is still returned" "$(echo "$out" | j 'len(d["hits"])')" "2"

# The filter is a pre-filter over whole tag tokens, and several tags intersect.
post k1 /v1/memory <<'EOF' >/dev/null
{"kind":"fact","title":"冷层","body":"对象存储放归档","tags":["归档策略","冷层"]}
EOF
check "tag filter is a whole-token match" \
  "$(get k1 "/v1/search?tag=%E5%BD%92%E6%A1%A3%E7%AD%96%E7%95%A5" | j 'len(d["hits"])')" "1"
check "tag filter rejects a tag fragment" \
  "$(get k1 "/v1/search?tag=%E5%BD%92%E6%A1%A3%E7%AD%96" | j 'len(d["hits"])')" "0"
check "two tags intersect" \
  "$(get k1 "/v1/search?tag=%E5%BD%92%E6%A1%A3%E7%AD%96%E7%95%A5&tag=%E5%86%B7%E5%B1%82" | j 'len(d["hits"])')" "1"
check "intersection reports each tag count" \
  "$(get k1 "/v1/search?tag=%E5%BD%92%E6%A1%A3%E7%AD%96%E7%95%A5&tag=%E5%86%B7%E5%B1%82" | j '",".join(str(t["count"]) for t in d["tag_counts"])')" "1,1"
check "intersection can be empty" \
  "$(get k1 "/v1/search?tag=%E5%BD%92%E6%A1%A3%E7%AD%96%E7%95%A5&tag=%E5%88%86%E9%A1%B5" | j 'len(d["hits"])')" "0"
check "tag filter carries via=tag" \
  "$(get k1 "/v1/search?tag=%E5%86%B7%E5%B1%82" | j 'd["hits"][0]["via"]')" "tag"

echo "== paging and budget"
# Distinct occurred_at values keep the rerank stable across pages: every page
# request touches its hits, and an even score would let that feedback reorder
# the next page.
for i in $(seq 1 12); do
  post k1 /v1/memory <<EOF >/dev/null
{"kind":"event","title":"分页样本 $i","body":"第 $i 条分页测试记录，用于验证总量与偏移","tags":["分页"],"occurred_at":"-$((i*30))d"}
EOF
done
first=$(get k1 "/v1/search?q=%E5%88%86%E9%A1%B5&limit=5")
check "first page size" "$(echo "$first" | j 'len(d["hits"])')" "5"
check "total reported" "$(echo "$first" | j 'd["total"]')" "12"
check "has_more on first page" "$(echo "$first" | j 'd["has_more"]')" "True"
check "page carries a hint" "$(echo "$first" | j 'len(d["hint"]) > 0')" "True"
check "page reports its budget" "$(echo "$first" | j 'd["budget_limit"]')" "3500"
second=$(get k1 "/v1/search?q=%E5%88%86%E9%A1%B5&limit=5&offset=5")
check "second page size" "$(echo "$second" | j 'len(d["hits"])')" "5"
check "pages do not overlap" \
  "$(python3 - <<PY
import json
a=json.loads('''$first''')["hits"]; b=json.loads('''$second''')["hits"]
print(len({h["id"] for h in a} & {h["id"] for h in b}) == 0)
PY
)" "True"
third=$(get k1 "/v1/search?q=%E5%88%86%E9%A1%B5&limit=5&offset=10")
check "last page has_more=false" "$(echo "$third" | j 'd["has_more"]')" "False"
check "deep offset warns about context" "$(echo "$third" | j '"翻页" in d.get("hint","")')" "True"
check "limit is capped" "$(get k1 "/v1/search?q=%E5%88%86%E9%A1%B5&limit=999" | j 'len(d["hits"]) <= 20')" "True"

echo "== timeline and delta"
post k1 /v1/memory <<'EOF' >/dev/null
{"kind":"event","title":"切换","body":"首选后端换到新的上游","tags":["路由"],"occurred_at":"2026-12-08"}
EOF
check "timeline lists rows" "$(get k1 "/v1/timeline?axis=occurred&limit=50" | j 'd["count"] > 0')" "True"
check "delta sums new rows" "$(get k1 "/v1/delta?since=-30d&bucket=week" | j 'd["new"] > 0')" "True"
check "delta counts supersede" "$(get k1 "/v1/delta?since=-30d&bucket=week" | j 'd["superseded"]')" "1"

echo "== isolation"
post k2 /v1/memory <<'EOF' >/dev/null
{"kind":"fact","body":"bob 自己的私有记录 OTTER7","tags":["私有"]}
EOF
check "bob cannot see alice rows" "$(get k2 "/v1/search?q=%E6%9C%8D%E5%8A%A1" | j 'len(d["hits"])')" "0"
check "alice cannot see bob rows" "$(get k1 "/v1/search?q=OTTER7" | j 'len(d["hits"])')" "0"
check "bob sees his own row" "$(get k2 "/v1/search?q=OTTER7" | j 'len(d["hits"])')" "1"

echo "== merge via supersedes"
A=$(echo '{"kind":"fact","body":"旧结论甲","tags":["合并"]}' | post k1 /v1/memory | j 'd["id"]')
C=$(echo '{"kind":"fact","body":"旧结论乙","tags":["合并"]}' | post k1 /v1/memory | j 'd["id"]')
out=$(get k1 /v1/memory/$A)
check "source is active before merge" "$(echo "$out" | j 'd["status"]')" "active"
merged=$(post k1 /v1/memory <<EOF
{"kind":"fact","body":"合并后的一句话结论","tags":["合并"],"supersedes":["$A","$C"]}
EOF
)
check "merge reports superseded count" "$(echo "$merged" | j 'd.get("superseded",0)')" "2"
check "source is superseded after merge" "$(get k1 /v1/memory/$A | j 'd["status"]')" "superseded"

echo "== governance"
before=$(get k1 /v1/stats)
out=$(curl -sS -H "Authorization: Bearer k1" -d '{"limit":100}' "$BASE/v1/archive")
check "archive moved rows" "$(echo "$out" | j 'd["archived"] > 0')" "True"
out=$(get k1 "/v1/maint?op=vacuum")
check "vacuum succeeded" "$(echo "$out" | j 'd["vacuumed"]')" "True"
check "vacuum shrank the file" "$(echo "$out" | j 'd["bytes_after"] < d["bytes_before"]')" "True"
check "stats still readable after vacuum" "$(get k1 /v1/stats | j 'd["active"] > 0')" "True"

echo "== daily stats"
get k1 "/v1/daily" >/dev/null
check "daily has today" "$(get k1 "/v1/daily?days=2" | j 'len(d["days"]) >= 1')" "True"
python3 - <<PY
import sqlite3
c = sqlite3.connect("$DIR/tenants/alice.db")
c.execute("insert or replace into stats_daily(day,reads,writes,searches,hits,updated_at) values('2020-01-01',9,9,9,9,0)")
c.commit()
PY
get k1 "/v1/daily" >/dev/null
python3 - <<PY
import sqlite3
c = sqlite3.connect("$DIR/tenants/alice.db")
left = [r[0] for r in c.execute("select day from stats_daily")]
print("PASS stats pruned to the retention window" if "2020-01-01" not in left else "FAIL old stats row survived")
PY
check "admin daily aggregates tenants" "$(curl -sS "$BASE/v1/admin/daily" | j '"bob" in [r["tenant"] for r in d["rows"]]')" "True"

echo "== export"
out=$(get k1 "/v1/export?since=-30d")
path=$(echo "$out" | j 'd["path"]')
[ -s "$path" ] && ok "export wrote a file" || bad "export file empty"
python3 - "$path" <<'PY'
import sys
raw = open(sys.argv[1], "rb").read()
print("PASS export is zstd" if raw[:4] == b"\x28\xb5\x2f\xfd" else "FAIL export is not zstd")
PY

echo "== mcp surface"
init=$(mcp k1 '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}')
check "initialize reports server name" "$(echo "$init" | j 'd["result"]["serverInfo"]["name"]')" "memvault"
check "initialize surfaces past tags" "$(echo "$init" | j '"标签回顾" in d["result"]["instructions"] and "分页×12" in d["result"]["instructions"]')" "True"
tools=$(mcp k1 '{"jsonrpc":"2.0","id":2,"method":"tools/list"}')
check "tool count is three" "$(echo "$tools" | j 'len(d["result"]["tools"])')" "3"
check "tool names" "$(echo "$tools" | j '",".join(sorted(t["name"] for t in d["result"]["tools"]))')" \
  "mem_forget,mem_recall,mem_save"
check "no ops tool on the agent surface" "$(echo "$tools" | j '"mem_admin" not in [t["name"] for t in d["result"]["tools"]]')" "True"
check "save schema states the caps" "$(echo "$tools" | j '"800" in [t for t in d["result"]["tools"] if t["name"]=="mem_save"][0]["description"]')" "True"
check "recall schema documents paging" "$(echo "$tools" | j '"offset" in [t for t in d["result"]["tools"] if t["name"]=="mem_recall"][0]["inputSchema"]["properties"]')" "True"
check "recall is marked read-only" "$(echo "$tools" | j '[t for t in d["result"]["tools"] if t["name"]=="mem_recall"][0]["annotations"]["readOnlyHint"]')" "True"
check "forget is marked destructive" "$(echo "$tools" | j '[t for t in d["result"]["tools"] if t["name"]=="mem_forget"][0]["annotations"]["destructiveHint"]')" "True"
check "save is marked idempotent" "$(echo "$tools" | j '[t for t in d["result"]["tools"] if t["name"]=="mem_save"][0]["annotations"]["idempotentHint"]')" "True"

call=$(mcp k1 '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"mem_recall","arguments":{"q":"服务"}}}')
check "mem_recall returns content" "$(echo "$call" | j '"content" in d["result"]')" "True"
call=$(mcp k1 '{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"mem_recall","arguments":{"scope":"profile"}}}')
check "profile scope works" "$(echo "$call" | j '"pref" in d["result"]["content"][0]["text"]')" "True"
call=$(mcp k1 '{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"mem_recall","arguments":{"scope":"tags"}}}')
txt=$(echo "$call" | j 'd["result"]["content"][0]["text"]')
check "tag scope lists the vocabulary" "$(echo "$txt" | j 'len(d["tags"])')" "12"
check "tag scope counts rows" "$(echo "$txt" | j '[t["count"] for t in d["tags"] if t["tag"]=="分页"][0]')" "12"
check "tag scope drops superseded-only tags" "$(echo "$txt" | j '"端口" in [t["tag"] for t in d["tags"]]')" "False"
check "tag scope keeps total" "$(echo "$txt" | j 'd["total"]')" "12"
call=$(mcp k1 '{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"mem_recall","arguments":{"scope":"tags","limit":2}}}')
txt=$(echo "$call" | j 'd["result"]["content"][0]["text"]')
check "tag scope honours limit" "$(echo "$txt" | j 'len(d["tags"])')" "2"
# JSON \u escapes keep the request ASCII on shells whose code page is not UTF-8.
call=$(mcp k1 '{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"mem_recall","arguments":{"tags":["\u5206\u9875"]}}}')
txt=$(echo "$call" | j 'd["result"]["content"][0]["text"]')
check "tag-filtered recall reports counts" "$(echo "$txt" | j 'd["tag_counts"][0]["count"]')" "12"
initb=$(mcp k2 '{"jsonrpc":"2.0","id":8,"method":"initialize","params":{}}')
check "initialize tags are per tenant" "$(echo "$initb" | j '"私有×1" in d["result"]["instructions"] and "分页" not in d["result"]["instructions"]')" "True"
call=$(mcp k2 '{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"mem_recall","arguments":{"scope":"tags"}}}')
txt=$(echo "$call" | j 'd["result"]["content"][0]["text"]')
check "tag scope is isolated" "$(echo "$txt" | j 'sorted(t["tag"] for t in d["tags"])')" "['私有']"
check "stats stay on HTTP" "$(get k1 "/v1/stats" | j 'd["active"] > 0')" "True"
m=$(get k1 "/v1/metrics")
echo "$m" | grep -q "memvault_operation_total" && ok "metrics expose operation counts" || bad "metrics missing operation counts"
echo "$m" | grep -q "memvault_http_requests_total" && ok "metrics expose HTTP counts" || bad "metrics missing HTTP counts"
check "metrics have no duplicate HELP" "$(echo "$m" | grep '^# HELP ' | awk '{print $3}' | sort | uniq -d | wc -l)" "0"
out=$(get k1 "/v1/maint?op=tags")
check "tag relation rebuilds" "$(echo "$out" | j 'd["rebuilt"]')" "True"
check "tag rebuild reports rows" "$(echo "$out" | j 'd["tag_rows"] > 0')" "True"
call=$(mcp k1 '{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"mem_admin","arguments":{"action":"stats"}}}')
check "removed ops tool is rejected" "$(echo "$call" | j '"error" in d')" "True"

echo "== resources"
if [ -r "/proc/$PID/status" ]; then
  rss=$(awk '/VmRSS/ {print $2}' "/proc/$PID/status")
  echo "INFO rss=${rss}kB"
  [ "$rss" -lt 60000 ] && ok "rss under 60 MB" || bad "rss ${rss}kB too high"
else
  echo "INFO rss check skipped (no /proc)"
fi

echo
if [ "$FAILS" -eq 0 ]; then echo "ALL GREEN"; else echo "$FAILS FAILURES"; fi
exit "$FAILS"
