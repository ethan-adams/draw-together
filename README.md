# Draw

Draw is a real-time, multiplayer diagram canvas: shapes, connectors, text, and freehand ink on a shared board, with live cursors. It runs on any number of stateless Go gateway nodes that share boards through Redis and Postgres, so people on different nodes still draw on the same board.

**Live demo:** [draw.ethanadams.dev](https://draw.ethanadams.dev) (two gateway nodes behind Caddy on one small server). Open a board in two windows to see it sync.

![Draw: connecting two labeled shapes, then dragging one around while the connector stays attached and follows](docs/demo.gif)

**Measured** on a local 3-node `kind` cluster running on one 2-CPU VM: 500 concurrent WebSocket clients at p95 34 ms and p99 66 ms broadcast latency with zero errors. At 3,000 clients there were still zero connection errors, but p95 latency rose to about 1.7 s as the VM ran out of CPU. Method and numbers: [loadtest/RESULTS.md](loadtest/RESULTS.md).

[![CI](https://github.com/ethan-adams/draw-together/actions/workflows/ci.yml/badge.svg)](https://github.com/ethan-adams/draw-together/actions/workflows/ci.yml)

## Run it locally

**One node** (needs Go 1.25+ and Node 24):

```bash
make dev    # builds the React UI, then serves it and the gateway on :8080
```

Open http://localhost:8080. The home page is a lobby: create a board, then open its URL in a second window. With no Redis or Postgres configured, the gateway runs on its own and keeps boards in memory.

**Two nodes, Redis, and Postgres** (needs Docker):

```bash
docker compose up --build    # load balancer on :8080, nodes on :8081 and :8082
```

The load balancer sends each window to `gw1` or `gw2` (the node name shows in the corner), and both see the same board. Boards are stored in Postgres, so a refresh or a late join on the other node replays the drawing. Two scripts check this without a browser:

```bash
go run loadtest/xnode_check.go     # PASS: a stroke on node gw1 reached a client on node gw2
go run loadtest/catchup_check.go   # PASS: a stroke drawn on gw1 replayed to a fresh client on gw2
```

**Kubernetes on kind** (needs Docker, kind, kubectl): 3 nodes, 3 gateway replicas, Redis, Postgres.

```bash
make kind-up        # create the cluster, build and load the image, deploy
make k8s-forward    # http://localhost:8080
make kind-down
```

To host it on a real server with HTTPS, see [deploy/prod](deploy/prod/README.md).

## Tests

```bash
make check    # gofmt, go vet, go test -race, web typecheck and build
```

CI ([.github/workflows/ci.yml](.github/workflows/ci.yml)) runs the same steps, confirms the generated GraphQL code matches the schema, and runs the two cross-node scripts above against the docker compose stack.

## Load test

[k6](https://k6.io) opens many WebSocket clients in rooms of 20. Each client draws about 5 times a second, and every receiver records how long each stroke took to arrive.

```bash
make loadtest CONNS=500                          # against docker compose
make kind-up && make k8s-loadtest CONNS=500      # in-cluster k6 Job, no port-forward in the path
```

Results and the bottleneck analysis are in [loadtest/RESULTS.md](loadtest/RESULTS.md).

## How it works

- **Gateway nodes are stateless.** Each one ([cmd/gateway](cmd/gateway/main.go)) holds WebSocket clients and a map of which board each is on. Any node can serve any board, so there are no sticky sessions.
- **Redis pub/sub moves edits between nodes.** A node delivers an edit to its own clients first, then publishes it to the board's channel. Frames carry the origin node id so a node skips its own echo, and a node subscribes to a board only while it has clients there ([internal/hub/redis.go](internal/hub/redis.go)).
- **Edits are small JSON ops:** `add` carries a whole object with its id, `erase` carries ids, `clear` wipes the board. The relay never parses them. Clients upsert by id, so replaying an `add` twice never creates a copy, and a move is just a new `add` for the same id.
- **Postgres keeps the op log, off the hot path.** The receiving node queues the op and a background writer batch-inserts every 200 ms or 500 ops. A new client replays the board's log in order ([internal/store/postgres.go](internal/store/postgres.go)). Cursors are never stored.
- **Two transports.** Live drawing uses raw WebSocket. Listing, creating, and deleting boards use a small GraphQL API at `/graphql`, built as a federation subgraph.
- **Shutdown loses nothing already received.** On SIGTERM a node stops accepting requests, closes sockets with "going away" so clients reconnect to another node, and flushes its Postgres queue. In a test that sent 250 ops to one node and stopped it at once, a fresh client on the other node replayed all 250 (origin/main before this change: 0).

More detail: [ARCHITECTURE.md](ARCHITECTURE.md) (diagram and state model), [DECISIONS.md](DECISIONS.md) (the trade-offs), [GRAPHQL.md](GRAPHQL.md) (the control plane), [DESIGN.md](DESIGN.md) (the UI design system).

## Known limits

- **Concurrent edits to the same object** are not merged. Each client keeps whichever version arrived last, so two people moving one shape at the same moment on different nodes can briefly see different results until a reload. Per-object conflict resolution is the next planned step.
- **Delivery is best effort.** A client whose send buffer is full misses frames, and the Postgres writer drops ops if its queue fills. This keeps one slow client from stalling a board, at the cost of possible gaps.
- **No accounts.** Anyone with a board link can draw on it or clear it. The server limits the damage one client can do (origin check, message size and shape checks, per-connection rate limits, a per-IP connection cap, and an admin token for deleting boards); see [SECURITY.md](SECURITY.md). Rate limits are kept per node, so N nodes allow N times the budget.
- **No snapshots yet.** A late joiner replays the full op log, including every past version of a moved object.

## License

MIT. See [LICENSE](LICENSE).
