#!/bin/sh
# bookmarkd 启动脚本（自带守护：进程异常退出 1 秒后自动拉起）
D=/data/bookmark
PID=$D/bookmarkd.pid
if [ -f "$PID" ] && kill -0 "$(cat "$PID")" 2>/dev/null; then
  echo "bookmarkd already running (pid $(cat "$PID"))"
  exit 0
fi
# 兜底：pid 文件丢失/过期但守护还在时，不要再起第二份（否则端口冲突、互相抢着重启）。
# 注意按守护循环特征匹配，不能匹配 'bin/bookmarkd'：部署 shell 的命令行里也会带这个词，会误判。
if ps -eo args | grep -q '[w]hile true; do'; then
  echo "bookmarkd already supervised, skip start"
  exit 0
fi
mkdir -p "$D/logs" "$D/data"
# 守护循环自己写 pid：setsid nohup 的 $! 在某些实现里是中间进程，会拿到错的 pid，
# 导致 stop.sh 停不掉守护、子进程被立刻重新拉起（cp: Text file busy）。
setsid nohup sh -c '
  D=$1
  echo $$ > "$D/bookmarkd.pid"
  while true; do
    "$D/bin/bookmarkd" -config "$D/config.yaml" >> "$D/logs/bookmarkd.log" 2>&1
    code=$?
    echo "$(date -Is) supervisor: bookmarkd exited code=$code, restart in 1s" >> "$D/logs/bookmarkd.log"
    sleep 1
  done
' sh "$D" >/dev/null 2>&1 < /dev/null &
sleep 1
echo "started pid $(cat "$PID" 2>/dev/null) (supervised)"
