# Security

## Reporting a problem

Please report security issues privately through GitHub: open the repository's
**Security** tab and choose **Report a vulnerability**. Do not open a public
issue with details. I will reply as soon as I can.

Only the `main` branch and the live demo built from it are maintained.

## What the server enforces

Draw has no accounts by design: anyone with a board link can draw on it. These
limits keep one client from hurting everyone else.

| Area | Guard | Where |
|---|---|---|
| WebSocket origin | Same-origin pages, plus origins listed in `ALLOWED_ORIGINS`. Other sites are refused with 403. | `internal/httpx/request.go` |
| Message size | 512 KiB per WebSocket message. | `internal/protocol/validate.go` |
| Message shape | Known types only; every field the canvas reads has the right type; caps on string lengths, stroke points, and erase ids. A cursor can only name its own connection. Invalid messages are dropped. | `internal/protocol/validate.go` |
| Message rate | Per connection: cursors 60/s, board edits about 10/s and 160 KiB/s, with short bursts. Extra messages are dropped. A connection that sends more than about 256 KiB/s of anything is closed. | `internal/hub/client.go` |
| Connections | Cap per client IP (`MAX_CONNS_PER_IP`, 50 in the production compose file) and per node (`MAX_CONNS`, default 10000, 2000 in production). | `internal/hub/hub.go` |
| Client IP | Per-IP limits count an IPv4 address, or an IPv6 /64. | `internal/httpx/request.go` |
| Stored history | 20,000 ops and 8 MiB per board; `MAX_STORE_MB` (default 1024) for all boards together. Ops past a limit are relayed but not stored. Clearing a board frees its space. | `internal/store/limits.go` |
| Board ids | 1 to 64 letters, digits, `-` or `_`. | `internal/protocol/validate.go` |
| GraphQL requests | 64 KiB body; query cost capped (aliases and `_entities` lists count); 40 requests per client IP, then 5 a second; the board list holds 200 boards and is shared between requests for 2 seconds. | `internal/gql/resolver.go` |
| `createBoard` | Title 1 to 80 characters; 5 per client IP, then 1 a minute. | `internal/gql/` |
| `deleteBoard` | Needs `Authorization: Bearer <ADMIN_TOKEN>`; disabled when `ADMIN_TOKEN` is unset. | `internal/gql/resolver.go` |
| GraphQL schema | Introspection and the playground are off when `DRAW_ENV=production`. | `cmd/gateway/main.go` |
| HTTP | Content-Security-Policy on the app, `nosniff`, no framing, header read timeout, idle timeout. | `internal/httpx/headers.go` |
| Container | Runs as a non-root user. In production: read-only filesystem, no capabilities, memory and process ceilings on every container. | `Dockerfile`, `deploy/prod/docker-compose.yml` |

## Known gaps

- Anyone with a board link can change or clear that board. Links are the only
  access control.
- Per-IP limits trust the `X-Forwarded-For` header only when `TRUST_PROXY=true`,
  which is meant for a gateway that is reachable only through the bundled Caddy.
- When the store is full (`MAX_STORE_MB`), new ops are not saved until someone
  clears a board or the owner deletes one. Nothing is evicted automatically.
- Anyone can register boards in the lobby, 5 at once and then 1 a minute per
  address. The lobby shows the newest 200.
- `github.com/gorilla/websocket` v1.5.3 has advisory GO-2026-6278 (weak
  randomness for the client-side mask key). The fix exists only in an untagged
  commit. The gateway is a server and does not mask frames; only the check
  scripts under `loadtest/` dial as clients.

## Automated checks

CI runs `go vet`, the tests with the race detector, a full-history secret scan
(gitleaks), and CodeQL for Go and TypeScript. Dependabot opens weekly update
PRs for Go modules, npm packages, GitHub Actions, and the Dockerfile.
