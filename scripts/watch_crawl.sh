#!/usr/bin/env bash
# 监控抓取进度：文档数达到目标后做一次搜索测试。
# 常驻模式下服务自己持续抓取（队列耗尽自动补种、重扫 sitemap、开下一轮），
# 本脚本只负责盯进度，达标后不停抓——抓取继续，结果写入 /tmp/qz_search_summary.txt。
# 用法: bash scripts/watch_crawl.sh [目标篇数] [搜索词]
set -u

BASE="${QZ_BASE:-http://127.0.0.1:8080}"
TARGET="${1:-10000}"
QUERY="${2:-Deepseek性能}"
INTERVAL="${QZ_INTERVAL:-15}"

log() { printf '[%s] %s\n' "$(date +%H:%M:%S)" "$*"; }

login() {
  curl -s -X POST "$BASE/api/v1/auth/login" -H 'Content-Type: application/json' \
    -d '{"username":"admin","password":"admin123"}' \
    | python3 -c 'import sys,json;print(json.load(sys.stdin)["token"])' 2>/dev/null
}

docs() {
  mysql -uqueryza -pqueryza queryza -N -e 'select count(*) from documents' 2>/dev/null | tail -1
}

api() {
  curl -s -H "Authorization: Bearer $TOKEN" "$BASE/api/v1/admin/$1"
}

TOKEN="$(login)"
[ -n "$TOKEN" ] || { log '登录失败，退出'; exit 1; }

stall=0
prev=0
while true; do
  d="$(docs)"
  [ -n "$d" ] || d=0
  st="$(api crawl/stats | python3 -c '
import sys, json
d = json.load(sys.stdin)
s = d["stats"]
print("round=%s fetched=%s inflight=%s pending=%s" % (s.get("round",0), s.get("fetched",0), s.get("inflight",0), d["queue"].get("pending",0)))
' 2>/dev/null || echo 'stats unavailable')"
  log "文档数 $d / $TARGET  ($st)"

  if [ "$d" -ge "$TARGET" ]; then
    log "已达标（抓取保持常驻，不停止）"
    break
  fi

  if [ "$d" -le "$prev" ]; then
    stall=$((stall+1))
  else
    stall=0
  fi
  prev="$d"
  # 连续 12 轮（约 3 分钟）零增长则报警但不退出，交由人工判断
  [ "$stall" -ge 12 ] && log "警告：连续 3 分钟无新增文档"

  sleep "$INTERVAL"
done

# ---- 搜索测试 ----
KEY="${QZ_KEY:-qz_fd9a84fddd4292c8b45bf52b0f3268d3e2e77f6c}"
log "搜索测试: $QUERY"
curl -s -H "X-API-Key: $KEY" --get --data-urlencode "q=$QUERY" --data 'top_k=10' \
  "$BASE/api/v1/search" > /tmp/qz_search_result.json
python3 - <<'PY' | tee /tmp/qz_search_summary.txt
import json
d = json.load(open('/tmp/qz_search_result.json'))
print('模式:', d.get('mode'), '耗时:', d.get('took_ms'), 'ms', '总数:', d.get('total'))
for i, h in enumerate(d.get('hits', [])[:10], 1):
    print(f"{i:2}. [{h.get('score', 0):.4f}] {h.get('title', '')[:60]}  {h.get('url', '')[:80]}")
PY
log '完成'
