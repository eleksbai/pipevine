# 本机构建：先编译出静态二进制 ./pipevine（CGO_ENABLED=0），再打镜像
FROM alpine:3.24
RUN apk add --no-cache ca-certificates
WORKDIR /app
COPY pipevine /usr/local/bin/pipevine
# 默认 config.yaml / routes.json，运行时 -v 挂载可覆盖
COPY config.yaml routes.json /app/
EXPOSE 6181
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD wget -q -O /dev/null http://127.0.0.1:6181/ || exit 1
ENTRYPOINT ["/usr/local/bin/pipevine"]
CMD ["-config", "/app/config.yaml"]

# docker run -d -p 6181:6181 pipevine:latest
