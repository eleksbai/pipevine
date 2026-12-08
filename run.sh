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
BIN=./pipevine
CONFIG=./config.yaml
LISTEN=:6181
CACHE_DIR=./cache
LOG_LEVEL=info
# 回源代理（环境变量 PIPEVINE_PROXY）：只在进程环境里生效，不写进 config.yaml。
# 写错 scheme 或端口会直接启动失败；想去掉代理就置 PROXY=""。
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
