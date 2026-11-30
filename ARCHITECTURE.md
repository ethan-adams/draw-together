# Architecture

## The problem

One logical whiteboard, many people, and more people than a single process should serve.
The design goal is **horizontal scale**: handle more clients by running more identical
gateway nodes, never by making one node bigger or special.

## One node

```mermaid
flowchart LR
  A[Browser A] -- WebSocket --> G[Gateway node]
  B[Browser B] -- WebSocket --> G
  G -- relay bytes --> A
  G -- relay bytes --> B
```

The gateway's `hub` is a content-agnostic byte relay: it tracks which clients are on which
board and forwards each inbound frame to the others. It never parses the drawing protocol.
The relay boundary is a plain "publish these bytes to this board," which is exactly the
shape Redis pub/sub takes. With no `REDIS_ADDR` or `POSTGRES_DSN` set (`make dev`), a
single node delivers in-process and keeps boards in memory.

## Many nodes, one board

```mermaid
flowchart LR
  subgraph Clients
    A[Browser A]
    B[Browser B]
    C[Browser C]
  end
  A -- WS --> G1[Gateway 1]
  B -- WS --> G2[Gateway 2]
  C -- WS --> G2
  G1 <-- pub/sub --> R[(Redis)]
  G2 <-- pub/sub --> R
  G1 & G2 --- P[(Postgres:\nop log + board list)]
```

An edit arrives at whichever node the client connected to. That node delivers it to its own
clients, publishes it to the board's Redis channel, and queues it for Postgres. Every other
node subscribed to that channel delivers it to its local clients. No node owns the board, so
adding replicas just adds capacity. Each gateway also serves the GraphQL control plane and
the static UI.

## Two transports, on purpose

- **Cold path (GraphQL):** list boards, create a board: rare, typed calls that benefit
  from a schema. Built as a gqlgen federation subgraph at `/graphql`; the lobby is its
  client. See [GRAPHQL.md](GRAPHQL.md).
- **Hot path (WebSocket):** cursors and strokes, many per second per client. Kept as a lean
  byte relay. See [DECISIONS.md](DECISIONS.md) for why this isn't GraphQL subscriptions.

## State model

- **Op log:** the ordered stream of edits for a board, each an id'd operation (`add` an
  object, `erase` objects, `clear`). Relayed to peers and appended per board; a late joiner
  replays it to reach the current board. The client holds the board as a retained scene of
  objects and draws it through a pan/zoom lens (so it survives resize and scales infinitely).
- **Snapshot:** a periodic materialization so a late joiner loads current state + a short
  tail instead of replaying everything. *(planned optimization)*
- **CRDT:** per-object last-write-wins so two people editing the *same* object converge
  without a lock. *(planned)* Today each client keeps whichever version of an object
  arrived last, so concurrent edits to one object can differ between clients until a reload.

## Status

Built:

- Single-node gateway and live canvas (byte relay, ping/pong, best-effort delivery)
- Redis pub/sub fan-out: multiple nodes serve one board (`docker compose up`)
- Durable boards and cross-node catch-up: op log in Postgres, written by an async batched
  writer and replayed on join
- GraphQL control plane: list, create, and delete boards, served as a gqlgen federation
  subgraph at `/graphql`; the lobby is its client (see [GRAPHQL.md](GRAPHQL.md)). No
  accounts by design.
- Kubernetes on `kind`: 3-node cluster, 3 stateless gateway replicas (an HPA manifest is
  included; it needs metrics-server)
- k6 load test and published results: see [loadtest/RESULTS.md](loadtest/RESULTS.md)
- Diagram canvas (React + TypeScript): a retained scene drawn through a pan/zoom lens, with
  shapes, edge-snapping connectors, text, freehand, and an eraser, in a documented design
  system (see [DESIGN.md](DESIGN.md))
- One-command production deploy: the whole stack on one host behind Caddy with automatic
  HTTPS (see [`deploy/prod`](deploy/prod))
- Abuse limits and graceful shutdown: origin allowlist, message validation, per-connection
  rate limits, per-IP connection cap, admin-only board deletion, and a SIGTERM path that
  flushes the Postgres queue (see [SECURITY.md](SECURITY.md) and ADR 6 in
  [DECISIONS.md](DECISIONS.md))

Not built yet:

- Per-object conflict resolution (CRDT) for concurrent edits to the same object
- Snapshot compaction of the op log
