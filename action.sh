#!/system/bin/sh
# KernelSU 模块页「执行」按钮：安装/更新后点一下即可生效，无需重启手机。
# WebUI 的「保存并重启」也调用本脚本，保证 watchdog 丢失时同样能把服务拉回来。
MODDIR=${0%/*}
DATA=/data/adb/agentcore

TZ_VALUE=$(getprop persist.sys.timezone 2>/dev/null)
[ -n "$TZ_VALUE" ] && export TZ="$TZ_VALUE"

mkdir -p "$DATA"
chmod 700 "$DATA" 2>/dev/null

# 结束旧实例，并等它真正退出：
# service.sh 先看 pidof，旧进程没退干净会被误判成「已在运行」而不再拉起。
PID=$(pidof agentcore 2>/dev/null)
if [ -n "$PID" ]; then
  kill $PID 2>/dev/null
  i=0
  while [ -n "$(pidof agentcore 2>/dev/null)" ] && [ "$i" -lt 5 ]; do
    sleep 1
    i=$((i + 1))
  done
  PID=$(pidof agentcore 2>/dev/null)
  [ -n "$PID" ] && kill -9 $PID 2>/dev/null
fi

# service.sh 自带守护循环单实例锁，并会立刻拉起服务（不等 5 秒轮询）
/system/bin/sh "$MODDIR/service.sh" "action"

# 最多等 10 秒（watchdog 每 5 秒轮询一次，3 秒不够会误报失败）
i=0
NEWPID=""
while [ "$i" -lt 10 ]; do
  NEWPID=$(pidof agentcore 2>/dev/null)
  [ -n "$NEWPID" ] && break
  sleep 1
  i=$((i + 1))
done
if [ -n "$NEWPID" ]; then
  echo "agentcore 已启动（pid $NEWPID）"
  echo "监听：$(grep -o '"listen"[^,]*' "$DATA/config.json" 2>/dev/null)"
else
  echo "启动失败，日志：$DATA/stdout.log"
  tail -n 10 "$DATA/stdout.log" 2>/dev/null
fi
