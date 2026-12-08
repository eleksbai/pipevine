#!/usr/bin/env bash
# Pipevine 镜像构建脚本：本机编译静态二进制，再打进 alpine 镜像。
#
#   ./build.sh            打 pipevine:当天日期 + pipevine:latest
#   ./build.sh 2026.12.08 打 pipevine:2026.12.08 + pipevine:latest
#
# 编译走 ./run.sh build（CGO_ENABLED=0 静态产物），镜像本身不含 go 工具链。
set -euo pipefail

cd "$(dirname "$0")"

if [ $# -gt 1 ]; then
	echo "用法: $0 [tag]" >&2
	exit 2
fi

TAG="${1:-$(date +%Y.%m.%d)}"
TAGS=(-t "pipevine:$TAG")
[ "$TAG" = "latest" ] || TAGS+=(-t pipevine:latest)

./run.sh build
docker build "${TAGS[@]}" --network host .

echo "[pipevine] 镜像就绪：pipevine:$TAG"
[ "$TAG" = "latest" ] || echo "[pipevine] 同时打了 pipevine:latest"
echo "[pipevine] 运行：docker run -d -p 6181:6181 pipevine:latest"
