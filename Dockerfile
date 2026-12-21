# 本机构建：先编译出静态二进制 ./pipevine（CGO_ENABLED=0），再打镜像
FROM alpine:3.24
# 构建期代理：只给下面 apk add 拉包用，不写进 ENV，容器运行时不继承
# （回源代理是 config.json 的 proxy 板块，与这里无关）。换地址 --build-arg PROXY=http://...，不需要就删掉这两行。
ARG PROXY=http://192.168.1.47:7897
RUN http_proxy="$PROXY" https_proxy="$PROXY" apk add --no-cache ca-certificates
# 运行身份固定 pipevine / 1000:1000（常见发行版的首个普通用户，bind mount 的宿主目录通常已是这个属主）。
# /app 要能写 config.inuse.json（热重载拒绝坏配置时留证据），/data 是唯一的数据卷挂载点，
# 缓存与配置都是它的子目录，两者 chown 给它；
# 命名卷与匿名卷继承镜像里这份属主，bind mount 则看宿主目录本身，非 1000 可写时进程启动即失败。
RUN addgroup -g 1000 -S pipevine \
    && adduser -u 1000 -S -D -G pipevine -h /app -s /sbin/nologin pipevine \
    && mkdir -p /app /data/cache /data/conf \
    && chown pipevine:pipevine /app /data /data/cache /data/conf
WORKDIR /app
COPY pipevine /usr/local/bin/pipevine
# 同一份 config.json 打进两处：/app 那份是出厂件（进程从不写它，页面「加载默认配置」读的就是它），
# /data/conf 那份是运行件（网页保存写这里，运行参数一律走环境变量）。
# 先建目录并 chown、再 COPY、最后才声明 VOLUME：顺序颠倒时 VOLUME 之后的写入进不了镜像层，
# 命名卷首次挂载拿不到这份种子，进程会因为「配置文件不存在」直接退出。
COPY config.json /app/config.json
COPY --chown=pipevine:pipevine config.json /data/conf/config.json
ENV PIPEVINE_LISTEN=:6181 \
    PIPEVINE_CACHE_DIR=/data/cache \
    PIPEVINE_CONFIG=/data/conf/config.json \
    PIPEVINE_LOG_LEVEL=info
# 一个卷装在 /data，卷内两个目录：cache/ 放缓存对象，conf/ 放运行件 config.json。
# 卷根目录本身进程从不写（写盘都落在子目录），但整卷备份、整卷换位置只做一次。
VOLUME /data
EXPOSE 6181
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD wget -q -O /dev/null http://127.0.0.1:6181/ || exit 1
USER pipevine:pipevine
ENTRYPOINT ["/usr/local/bin/pipevine"]

# docker run -d --name pipevine --restart unless-stopped -p 6181:6181 -v pipevine-data:/data pipevine:latest
# bind mount 宿主目录时该目录要 1000:1000 可写：mkdir -p /srv/pipevine/{cache,conf} && cp config.json /srv/pipevine/conf/ && chown -R 1000:1000 /srv/pipevine
# bind mount 不会从镜像里拿种子（只有命名卷首次挂载会），conf/config.json 缺了进程直接退出。
# 配置别挂成单个文件：热重载按路径重读、保存靠同目录 rename，bind mount 单文件会让两者都失效。
