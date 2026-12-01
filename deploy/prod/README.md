# Deploy Draw to a server

Host the whole thing on one small Linux box: a cheap VPS, a spare machine, a
Raspberry Pi. You get real multiplayer (two gateway nodes sharing boards through
Redis, durable in Postgres) behind Caddy with automatic HTTPS. No Kubernetes
required; that's for the scale story, not for running one instance.

Requirements: a server with a public IP, and a domain you can point at it.

## One command on a fresh Ubuntu box

SSH in, then:

```bash
export DRAW_DOMAIN=board.example.com
curl -fsSL https://raw.githubusercontent.com/ethan-adams/draw-together/main/deploy/prod/bootstrap.sh | sudo -E bash
```

That installs Docker, turns on a firewall (SSH + web only) and automatic
security updates, clones the repo, generates a database password and an admin
token, and starts the stack. Point `board.example.com`'s DNS (an A record) at the server's IP first so
Caddy can get a certificate on start. Give it ~30s, then open the URL.

## Manual, step by step

On any host with Docker + the Compose plugin:

```bash
git clone https://github.com/ethan-adams/draw-together.git
cd draw-together/deploy/prod
cp .env.example .env
# edit .env: set DRAW_DOMAIN, a strong POSTGRES_PASSWORD, and (optional) ADMIN_TOKEN
docker compose --env-file .env up -d --build
```

Open ports **80** and **443** to the world and leave the rest closed.

## Updating

```bash
cd /opt/draw-together && git pull
cd deploy/prod && docker compose --env-file .env up -d --build
```

Boards survive updates and reboots: Postgres and Caddy's certificates live in
named Docker volumes, and every service restarts on its own.

## Production settings

The compose file runs the gateways with `DRAW_ENV=production` (no GraphQL
introspection or playground), `TRUST_PROXY=true` (per-IP limits read the
address Caddy forwards), `ALLOWED_ORIGINS=https://$DRAW_DOMAIN`, at most 50
sockets per client IP and 2000 per gateway (`MAX_CONNS`), and at most 1 GiB of
stored drawing history (`MAX_STORE_MB`). Every container has a memory and
process ceiling so the stack cannot starve other things on the same box; the
defaults and how to change them are in `.env.example`. `ADMIN_TOKEN` from `.env` guards `deleteBoard`; leave it
empty and nobody can delete boards. See [SECURITY.md](../../SECURITY.md).

## What's running

| Service | Role |
|---------|------|
| `caddy` | HTTPS + load balancer across the gateway nodes |
| `gw1`, `gw2` | Stateless gateway nodes (WebSocket + static UI) |
| `redis` | Cross-node fan-out (pub/sub) |
| `postgres` | Durable board op log (named volume `pgdata`) |

Two gateway nodes on one box is the same design that scales to many nodes on a
cluster. It just proves the cross-node path is real in production, too.
