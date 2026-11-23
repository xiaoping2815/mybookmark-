# syntax=docker/dockerfile:1
# ── 构建阶段 ────────────────────────────────────────────────
FROM golang:1.23-alpine AS build
WORKDIR /src

# 国内构建：默认走代理，海外可 --build-arg GOPROXY=direct / GOSUMDB=sum.golang.org
ARG GOPROXY=https://goproxy.cn,direct
ARG GOSUMDB=off
ENV CGO_ENABLED=0 GOPROXY=${GOPROXY} GOSUMDB=${GOSUMDB}

COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/bookmarkd ./cmd/bookmarkd

# ── 运行阶段（distroless：无 shell、无包管理器，攻击面最小）──
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/bookmarkd /usr/local/bin/bookmarkd
WORKDIR /data
VOLUME ["/data"]
EXPOSE 8080
# 容器内必须监听 0.0.0.0，否则端口发布无法连入（compose 里也显式覆盖）
ENV LISTEN_ADDR=0.0.0.0:8080 \
    DATA_DIR=/data \
    TZ=Asia/Shanghai
ENTRYPOINT ["/usr/local/bin/bookmarkd", "-config", "/etc/bookmark/config.yaml"]
