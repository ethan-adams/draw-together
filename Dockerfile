# 1) Build the React UI to static assets.
FROM node:24-alpine AS web
WORKDIR /web
# npm ci installs exactly what the lockfile pins (with its integrity hashes)
# and fails if the lockfile is missing or out of step with package.json.
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

# 2) Build a small static gateway binary.
FROM golang:1.26.11-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /out/gateway ./cmd/gateway

# 3) Minimal runtime image with the binary + built UI, run as a non-root user.
#    (busybox wget, already in alpine, serves the healthcheck.)
FROM alpine:3.23
WORKDIR /app
RUN adduser -D -H -u 10001 draw
COPY --from=build /out/gateway /app/gateway
COPY --from=web /web/dist /app/web
ENV WEB_DIR=/app/web
USER draw
EXPOSE 8080
HEALTHCHECK --interval=5s --timeout=3s --retries=5 \
  CMD wget -qO- http://localhost:8080/healthz || exit 1
ENTRYPOINT ["/app/gateway"]
