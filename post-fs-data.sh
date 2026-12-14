#!/system/bin/sh
# post-fs-data：开机最早的模块钩子（/data 刚挂载完，system_server 还没起来）。
#
# 这里只补 watchdog 循环（幂等），不启动 agentcore：
# 早期阶段网络/系统服务都没就绪，真正拉起服务交给 service.sh（late_start）。
# 作用：即使 late_start 阶段的钩子因故没执行，watchdog 也已经在跑，
# 最迟 5 秒内会把服务拉起来，形成两层保底。
MODDIR=${0%/*}
WATCHDOG_ONLY=1
export WATCHDOG_ONLY
/system/bin/sh "$MODDIR/service.sh" "post-fs-data"
