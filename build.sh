#!/usr/bin/env bash
# Pipevine 镜像构建脚本：本机编译静态二进制，再打进 alpine 镜像。
#
#   ./build.sh                                  打 pipevine:当天日期 + pipevine:latest，只留本机
#   ./build.sh 2026.12.08                        打 pipevine:2026.12.08 + pipevine:latest
#   ./build.sh --push-acr                        构建后推阿里容器镜像仓库
#   ./build.sh --push-dockerhub                  构建后推 Docker Hub
#   ./build.sh 2026.12.08 --push-acr --push-dockerhub   指定 tag 并两个仓库都推
#
# 编译走 ./run.sh build（CGO_ENABLED=0 静态产物），镜像本身不含 go 工具链。
# push 不做登录检查，未登录或无权建库时 docker 自己报错退出。登录：
#   docker login crpi-xv8589d4arr9fcmd.cn-guangzhou.personal.cr.aliyuncs.com   # 用户名 eleksbai
#   docker login                                                               # 用户名 eleksbai
set -euo pipefail

cd "$(dirname "$0")"

# ACR 沿用 comfy-box 的个人版实例与 eb_public 命名空间
ACR_REPO=crpi-xv8589d4arr9fcmd.cn-guangzhou.personal.cr.aliyuncs.com/eb_public/pipevine
DOCKERHUB_REPO=docker.io/eleksbai/pipevine

usage() {
	echo "用法: $0 [tag] [--push-dockerhub] [--push-acr]"
}

TAG=
PUSH_DOCKERHUB=0
PUSH_ACR=0
for arg in "$@"; do
	case "$arg" in
	--push-dockerhub) PUSH_DOCKERHUB=1 ;;
	--push-acr) PUSH_ACR=1 ;;
	-h | --help)
		usage
		exit 0
		;;
	-*)
		echo "未知选项：$arg" >&2
		usage >&2
		exit 2
		;;
	*)
		if [ -n "$TAG" ]; then
			echo "只能给一个 tag：已有 $TAG，又来 $arg" >&2
			usage >&2
			exit 2
		fi
		TAG="$arg"
		;;
	esac
done
TAG="${TAG:-$(date +%Y.%m.%d)}"

TAGS=(pipevine:"$TAG")
[ "$TAG" = "latest" ] || TAGS+=(pipevine:latest)

tag_args=()
for t in "${TAGS[@]}"; do tag_args+=(-t "$t"); done

./run.sh build
docker build "${tag_args[@]}" --network host .

# 本地打了几个 tag 就推几个，远端与本地一致，别只上 latest 让日期 tag 断在本地。
push_repo() {
	local repo=$1 t dst
	for t in "${TAGS[@]}"; do
		dst="$repo:${t#pipevine:}"
		docker tag "$t" "$dst"
		docker push "$dst"
		echo "[pipevine] 已推送 $dst"
	done
}

if [ "$PUSH_DOCKERHUB" = 1 ]; then
	push_repo "$DOCKERHUB_REPO"
fi
if [ "$PUSH_ACR" = 1 ]; then
	push_repo "$ACR_REPO"
fi

echo "[pipevine] 镜像就绪：pipevine:$TAG"
[ "$TAG" = "latest" ] || echo "[pipevine] 同时打了 pipevine:latest"
echo "[pipevine] 运行：docker run -d --name pipevine --restart unless-stopped -p 6181:6181 pipevine:latest"
