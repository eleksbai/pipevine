# 本机构建：先编译出静态二进制 ./pipevine（CGO_ENABLED=0），再打镜像
FROM alpine:3.24
# 构建期代理：只给下面 apk add 拉包用，不写进 ENV，容器运行时不继承
# （回源代理仍由 PIPEVINE_PROXY 决定）。换地址 --build-arg PROXY=http://...，不需要就删掉这两行。
ARG PROXY=http://192.168.1.47:7897
RUN http_proxy="$PROXY" https_proxy="$PROXY" apk add --no-cache ca-certificates
# 运行身份固定 pipevine / 1000:1000（常见发行版的首个普通用户，bind mount 的宿主目录通常已是这个属主）。
# /app 要能写 routes.inuse.json（热重载拒绝坏配置时留证据），/data/cache 是缓存卷挂载点，两者 chown 给它；
# 命名卷与匿名卷继承镜像里这份属主，bind mount 则看宿主目录本身，非 1000 可写时进程启动即失败。
RUN addgroup -g 1000 -S pipevine \
    && adduser -u 1000 -S -D -G pipevine -h /app -s /sbin/nologin pipevine \
    && mkdir -p /app /data/cache \
    && chown pipevine:pipevine /app /data/cache
WORKDIR /app
COPY pipevine /usr/local/bin/pipevine
# 只带默认路由映射，运行时 -v 挂载可覆盖；运行参数一律走环境变量。
COPY routes.json /app/routes.json
ENV PIPEVINE_LISTEN=:6181 \
    PIPEVINE_CACHE_DIR=/data/cache \
    PIPEVINE_ROUTES=/app/routes.json \
    PIPEVINE_LOG_LEVEL=info
VOLUME /data/cache
EXPOSE 6181
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD wget -q -O /dev/null http://127.0.0.1:6181/ || exit 1
USER pipevine:pipevine
ENTRYPOINT ["/usr/local/bin/pipevine"]

# docker run -d --name pipevine --restart unless-stopped -p 6181:6181 -v pipevine-cache:/data/cache pipevine:latest
# bind mount 宿主目录时该目录要 1000:1000 可写：chown 1000:1000 /srv/pipevine-cache
