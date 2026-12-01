# syntax=docker/dockerfile:1

# 基础镜像可用构建参数换成可用的镜像站（见 README「网络受限 / 镜像加速」）。
ARG GOLANG_IMAGE=golang:1.25-alpine
ARG ALPINE_IMAGE=alpine:3.20

FROM ${GOLANG_IMAGE} AS build
WORKDIR /src
COPY . ./
# 前端资源通过 //go:embed web 打进二进制，构建上下文必须带上 web/。
# 稀疏检出（git sparse-checkout set deploy）会保留根文件但漏掉 web/，这里给出明确提示。
RUN test -f web/index.html || { \
      echo "ERROR: 构建上下文里没有 web/ 目录。" >&2; \
      echo "       稀疏检出请先执行: git sparse-checkout add web（或 git sparse-checkout disable）" >&2; \
      exit 1; \
    }
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/qoder-relay-web .

FROM ${ALPINE_IMAGE}
RUN apk add --no-cache ca-certificates tzdata && adduser -D -H -u 10001 relay
COPY --from=build /out/qoder-relay-web /usr/local/bin/qoder-relay-web
RUN mkdir -p /data && chown relay:relay /data
USER relay
ENV RELAY_ADDR=:8317 \
    RELAY_DATA_DIR=/data \
    RELAY_DEFAULT_EDITION=domestic \
    RELAY_CHECKIN_ENABLED=true \
    RELAY_CHECKIN_HOUR=8 \
    RELAY_CHECKIN_MINUTE=30 \
    TZ=Asia/Shanghai
VOLUME ["/data"]
EXPOSE 8317
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s \
  CMD wget -q -O - http://127.0.0.1:8317/healthz || exit 1
ENTRYPOINT ["/usr/local/bin/qoder-relay-web"]
