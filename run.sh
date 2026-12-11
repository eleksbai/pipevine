#!/usr/bin/env bash
# Pipevine 启动脚本。
#
#   ./run.sh          编译后用写死的参数前台启动（默认）
#   ./run.sh start    同上，显式写法
#   ./run.sh build    只编译
#   ./run.sh run      只启动（不编译，用现有二进制）
#
# Ctrl-C 即退出（服务端会做优雅关闭）。
set -euo pipefail

cd "$(dirname "$0")"

# ---- 写死的参数 ----
# 运行参数只有一个来源：PIPEVINE_* 环境变量（flag 可一次性覆盖，见 internal/config/env.go）。
# 没有配置文件——改这些值就改这里，然后重启进程。
BIN=./pipevine
export PIPEVINE_LISTEN=:6181
export PIPEVINE_CACHE_DIR=./cache
export PIPEVINE_LOG_LEVEL=info
export PIPEVINE_ROUTES=./routes.json
# 回源代理：只在进程环境里生效。写错 scheme 或端口会直接启动失败；想去掉代理就置 PROXY=""。
PROXY=http://192.168.1.47:7897

# 本机 Go 可能装在用户目录（未进系统 PATH）。
export PATH="$HOME/.local/go/bin:/usr/local/go/bin:$PATH"

do_build() {
	# CGO_ENABLED=0：静态二进制，本地和 alpine 镜像里都能直接跑
	CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags "-s -w" -o "$BIN" ./cmd/pipevine
	echo "[pipevine] 编译完成：$BIN（静态）"
}

do_run() {
	[ -x "$BIN" ] || { echo "[pipevine] 找不到可执行文件 $BIN，先执行 ./run.sh build" >&2; exit 1; }
	if [ -n "$PROXY" ]; then
		export PIPEVINE_PROXY="$PROXY"
		echo "[pipevine] 回源代理 $PIPEVINE_PROXY"
	else
		unset PIPEVINE_PROXY
		echo "[pipevine] 回源直连（未设 PIPEVINE_PROXY）"
	fi
	# 实际启动命令：不带 flag，运行参数全部来自上面导出的 PIPEVINE_*
	echo "+ $BIN  (listen $PIPEVINE_LISTEN, cache $PIPEVINE_CACHE_DIR, routes $PIPEVINE_ROUTES, log $PIPEVINE_LOG_LEVEL)"
	exec "$BIN"
}

case "${1:-start}" in
start) do_build; do_run ;;
build) do_build ;;
run)   do_run ;;
*)
	echo "用法: $0 [start|build|run]" >&2
	exit 2
	;;
esac
