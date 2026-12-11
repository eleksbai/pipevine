# 本机构建：先编译出静态二进制 ./pipevine（CGO_ENABLED=0），再打镜像
FROM alpine:3.24
RUN apk add --no-cache ca-certificates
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
ENTRYPOINT ["/usr/local/bin/pipevine"]

# docker run -d -p 6181:6181 -v /srv/pipevine-cache:/data/cache pipevine:latest
