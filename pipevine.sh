#!/usr/bin/env bash
# Pipevine 启动脚本。
#
#   ./pipevine.sh          编译后用写死的参数前台启动（默认）
#   ./pipevine.sh start    同上，显式写法
#   ./pipevine.sh build    只编译
#   ./pipevine.sh run      只启动（不编译，用现有二进制）
#
# Ctrl-C 即退出（服务端会做优雅关闭）。
set -euo pipefail

cd "$(dirname "$0")"

# ---- 写死的参数 ----
BIN=./pipevine
CONFIG=./config.yaml
LISTEN=:6181
CACHE_DIR=./cache
LOG_LEVEL=info

# 本机 Go 可能装在用户目录（未进系统 PATH）。
export PATH="$HOME/.local/go/bin:/usr/local/go/bin:$PATH"

do_build() {
	go build -trimpath -ldflags "-s -w" -o "$BIN" ./cmd/pipevine
	echo "[pipevine] 编译完成：$BIN"
}

do_run() {
	[ -x "$BIN" ] || { echo "[pipevine] 找不到可执行文件 $BIN，先执行 ./pipevine.sh build" >&2; exit 1; }
	# 实际启动命令（与下面 exec 完全一致）
	echo "+ $BIN -config $CONFIG -listen $LISTEN -cache-dir $CACHE_DIR -log-level $LOG_LEVEL"
	exec "$BIN" \
		-config "$CONFIG" \
		-listen "$LISTEN" \
		-cache-dir "$CACHE_DIR" \
		-log-level "$LOG_LEVEL"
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
