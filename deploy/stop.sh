#!/bin/sh
# 停掉守护循环 + 实际进程
D=/data/bookmark
PID=$D/bookmarkd.pid
# 先杀守护循环，否则它会在 1 秒内把工作进程重新拉起（部署时表现为 Text file busy）
if [ -f "$PID" ]; then
  kill "$(cat "$PID")" 2>/dev/null
fi
# 兜底：按命令行特征找到守护循环（避免误杀执行本脚本的远程 shell）
for p in $(ps -eo pid,args | grep '[w]hile true; do' | awk '{print $1}'); do
  kill "$p" 2>/dev/null
done
# 注意：不能用 pkill -f "$D/bin/bookmarkd"，那会连带杀掉正在执行本脚本的远程 shell
pkill -x bookmarkd 2>/dev/null
# 等进程真正退出，最多 5 秒
i=0
while [ $i -lt 10 ]; do
  if ! pgrep -x bookmarkd >/dev/null 2>&1 && ! ps -eo args | grep -q '[w]hile true; do'; then
    break
  fi
  sleep 0.5
  i=$((i + 1))
done
pkill -9 -x bookmarkd 2>/dev/null
for p in $(ps -eo pid,args | grep '[w]hile true; do' | awk '{print $1}'); do
  kill -9 "$p" 2>/dev/null
done
rm -f "$PID"
echo "stopped"
