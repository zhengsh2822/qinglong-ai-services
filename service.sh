#!/system/bin/sh
# 主启动器：由 ksud 在 late_start 以 root 执行，也可被 post-fs-data.sh /
# boot-completed.sh / action.sh / WebUI 重复调用。
#
# 设计要点：
#   1) 幂等：任何一次执行都要保证「watchdog 存活」+「服务被拉起」；
#   2) 不等待 sys.boot_completed：KSU 在 late_start 执行本脚本时该属性通常还是 0，
#      旧实现在这里 sleep 轮询最多 120 秒，一旦这次执行被中断，watchdog 就永远
#      起不来，且开机阶段没有任何日志可查（2026-12-14 重启后 5 小时无服务即此因）。
#      agentcore 自带网络退避重连，等待全部交给进程内部；
#   3) 每次执行向 boot.log 追加一行诊断，重启后可确认自启链路走到了哪一步。
#
# 用法：service.sh [来源标签]
#   环境变量 WATCHDOG_ONLY=1 时只补守护循环、不启动服务（供 post-fs-data.sh 使用，
#   那个阶段 system_server 还没起来，服务交给 late_start）。
MODDIR=${0%/*}
DATA=/data/adb/agentcore
PIDFILE="$DATA/watchdog.pid"
RUN="$MODDIR/run.sh"
SOURCE="${1:-manual}"
WATCHDOG_ONLY="${WATCHDOG_ONLY:-0}"

TZ_VALUE=$(getprop persist.sys.timezone 2>/dev/null)
[ -n "$TZ_VALUE" ] && export TZ="$TZ_VALUE"

mkdir -p "$DATA"
chmod 700 "$DATA" 2>/dev/null

log_boot() {
  MODE=full
  [ "$WATCHDOG_ONLY" = "1" ] && MODE=watchdog-only
  # post-fs-data 阶段 RTC 还没校准，date 会输出 1970/1971 年，标成 early-boot 更直观
  TS=$(date '+%Y-%m-%d %H:%M:%S')
  case "$TS" in
    196*|197*) TS="early-boot" ;;
  esac
  echo "$TS stage=$1 source=$SOURCE mode=$MODE boot=$(getprop sys.boot_completed) watchdog=$(cat "$PIDFILE" 2>/dev/null) agentcore=$(pidof agentcore 2>/dev/null)" >>"$DATA/boot.log" 2>/dev/null
  # 只保留最近 200 行，模块长期使用也不会无限增长
  tail -n 200 "$DATA/boot.log" >"$DATA/.boot.log.tmp" 2>/dev/null && mv "$DATA/.boot.log.tmp" "$DATA/boot.log" 2>/dev/null
}

log_boot enter

# 守护循环单实例：pidfile 由循环第一行写入（记录循环自身 pid），
# 这样即使 setsid 另外 fork 过也能准确判断存活。
#
# 注意：kill -0 对僵尸进程（state=Z）同样返回成功，父进程 init 回收前会有窗口期，
# 只用 kill -0 会把刚被 kill 的守护误判成「还活着」而跳过重建（2026-12-14 实测踩到）。
# 因此再读一次 /proc/PID/stat 的 state 字段把僵尸排除掉。
WATCHDOG_ALIVE=0
if [ -f "$PIDFILE" ]; then
  OLD=$(cat "$PIDFILE" 2>/dev/null)
  if [ -n "$OLD" ] && kill -0 "$OLD" 2>/dev/null; then
    OLD_STATE=$(awk '{print $3}' "/proc/$OLD/stat" 2>/dev/null)
    [ "$OLD_STATE" != "Z" ] && WATCHDOG_ALIVE=1
  fi
fi

if [ "$WATCHDOG_ALIVE" = "0" ]; then
  # oom_score_adj 收紧到 -1000：KSU 的 su 环境实测给的是 -950，这里再拉满一档，
  # 尽量降低 watchdog 被 LMK 回收后无人重建的概率（服务本身继承该值）。
  LOOP="echo \$\$ >'$PIDFILE'; echo -1000 >/proc/\$\$/oom_score_adj 2>/dev/null; while true; do if ! pidof agentcore >/dev/null 2>&1; then '$RUN'; fi; sleep 5; done"
  if command -v setsid >/dev/null 2>&1; then
    setsid /system/bin/sh -c "$LOOP" >>"$DATA/watchdog.log" 2>&1 &
  else
    nohup /system/bin/sh -c "$LOOP" >>"$DATA/watchdog.log" 2>&1 &
  fi
  sleep 1
fi

# post-fs-data 阶段只补守护循环，不启动服务
if [ "$WATCHDOG_ONLY" = "1" ]; then
  log_boot "watchdog-only-exit"
  exit 0
fi

# 立即拉起一次：WebUI「保存并重启」与模块 Action 都走这里，
# 不依赖 watchdog 轮询，避免用户点了按钮却看不到服务起来。
if ! pidof agentcore >/dev/null 2>&1; then
  if command -v setsid >/dev/null 2>&1; then
    setsid /system/bin/sh "$RUN" >>"$DATA/stdout.log" 2>&1 &
  else
    nohup /system/bin/sh "$RUN" >>"$DATA/stdout.log" 2>&1 &
  fi
  sleep 1
fi

log_boot exit
