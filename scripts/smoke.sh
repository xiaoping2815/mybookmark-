#!/usr/bin/env bash
# 冒烟测试：启动服务并检查关键端点（不依赖真实百度账号）
set -euo pipefail
cd "$(dirname "$0")/.."
source scripts/dev-env.sh

TMPDIR=$(mktemp -d)
PORT=${PORT:-18080}
export LISTEN_ADDR="127.0.0.1:$PORT"
export DATA_DIR="$TMPDIR/data"
export APP_BASE_URL="http://127.0.0.1:$PORT"
export APP_REDIRECT_URI="http://127.0.0.1:$PORT/oauth/callback"
export BAIDU_APP_KEY="smoke-key"
export BAIDU_SECRET_KEY="smoke-secret"
export TOKEN_ENC_KEY="$(openssl rand -hex 32)"
export CLIPBOARD_ENC_KEY="$(openssl rand -hex 32)"

go build -o "$TMPDIR/bookmarkd" ./cmd/bookmarkd
"$TMPDIR/bookmarkd" -config /dev/null >"$TMPDIR/server.log" 2>&1 &
PID=$!
trap 'kill $PID 2>/dev/null || true; rm -rf "$TMPDIR"' EXIT

for i in $(seq 1 50); do
  if curl -fsS "http://127.0.0.1:$PORT/api/v1/health" >/dev/null 2>&1; then break; fi
  sleep 0.2
done

fail=0
check() {
  local name=$1 want=$2 url=$3 method=${4:-GET}
  local got
  got=$(curl -s -o /dev/null -w "%{http_code}" -X "$method" "$url" || echo 000)
  if [ "$got" = "$want" ]; then echo "ok   $name ($got)"; else echo "FAIL $name (got $got want $want)"; fail=1; fi
}

check "health"            200 "http://127.0.0.1:$PORT/api/v1/health"
check "static css"        200 "http://127.0.0.1:$PORT/static/app.css"
check "login page"        200 "http://127.0.0.1:$PORT/login"
check "root redirects"    302 "http://127.0.0.1:$PORT/"
check "api unauthorized"  401 "http://127.0.0.1:$PORT/api/v1/bookmarks"
check "logout wrong verb" 405 "http://127.0.0.1:$PORT/logout" GET

if [ $fail -ne 0 ]; then
  echo "--- server log ---"
  tail -40 "$TMPDIR/server.log"
  exit 1
fi
echo "smoke test passed"
