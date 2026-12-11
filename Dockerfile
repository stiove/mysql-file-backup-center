# Vue 管理页面与 Go 服务均在构建阶段生成。
FROM node:24-bookworm-slim AS web
WORKDIR /src
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

FROM golang:1.25-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -o /out/backup-center ./cmd/backup

# MySQL 8.0 与 8.4 分别使用同一系列的 mysqldump 读取日志位点。
FROM mysql:8.0 AS mysql80
FROM mysql:8.4
WORKDIR /app
COPY --from=mysql80 /usr/bin/mysqldump /opt/mysql80/bin/mysqldump
RUN /opt/mysql80/bin/mysqldump --version && mysqldump --version && mysql --version
COPY --from=build /out/backup-center /app/backup-center
COPY --from=web /src/dist /app/web
ENTRYPOINT ["/app/backup-center"]
CMD []
