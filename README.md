# Draw

[![CI](https://github.com/ethan-adams/draw-together/actions/workflows/ci.yml/badge.svg)](https://github.com/ethan-adams/draw-together/actions/workflows/ci.yml)

Draw is a multiplayer whiteboard. Shapes, connectors, text and freehand drawing
on a shared board, with everyone's cursor showing up live. It runs on a bunch of
identical Go servers, and people connected to different servers still see the
same board.

Try it at [draw.ethanadams.dev](https://draw.ethanadams.dev). Open a board in two
windows and draw in one of them.

![Draw: connecting two labeled shapes, then dragging one around while the connector follows](docs/demo.gif)

## Why I built this

I wanted to build a real-time system that scales by adding more of the same
server, instead of making one server bigger, and then actually measure it instead
of just saying it scales. A whiteboard is a good excuse for that because everyone
gets it right away. You draw in one window and it shows up in the other.

The drawing app is kind of the vehicle here. What I care about is that the
servers don't hold anything that matters. You can kill one or add three more, and
people on different servers keep drawing on the same board.

## What I was trying to learn

Fan-out across servers. Each server sends an edit to its own clients first, then
publishes it to Redis so the other servers can pass it along. There's a bunch of
small stuff that comes with that, like a server ignoring its own echo, and only
subscribing to boards it actually has people on.

Kubernetes and load testing. I run it on a local kind cluster with an autoscaler
and hit it with k6 so I'd have real numbers. On a 2 CPU VM it handled 500 clients
with a p99 of 66 ms. At 3,000 clients it still didn't drop a single connection,
but latency went up to about 1.7 seconds because the machine ran out of CPU. The
details are in [loadtest/RESULTS.md](loadtest/RESULTS.md).

Design. This was the first project on my shared design system,
[ea-design](https://github.com/ethan-adams/ea-design). The board is a solid
surface, and the glass effect only goes on the small floating toolbars, so the
blur never sits on top of the canvas while it's repainting.

Shutting down cleanly. This one I learned the hard way, recently. I tested what
happens when you send 250 edits to a server and stop it right away. Before the
fix, 0 of the 250 made it to the database. Now the server stops taking new work,
tells clients to reconnect somewhere else, and flushes what it has, and all 250
make it.

## Run it locally

One server (needs Go 1.25+ and Node 24):

```bash
make dev    # builds the React UI, then serves it and the server on :8080
```

Open http://localhost:8080, make a board, and open its link in a second window.
With no Redis or Postgres set up, it runs on its own and keeps boards in memory.

Two servers with Redis and Postgres (needs Docker):

```bash
docker compose up --build    # load balancer on :8080, servers on :8081 and :8082
```

The load balancer sends each window to `gw1` or `gw2` (the server name shows in
the corner), and both see the same board. Boards are saved in Postgres, so if you
refresh or join late on the other server, the drawing replays. These two scripts
check that without a browser:

```bash
go run loadtest/xnode_check.go     # a stroke on gw1 reaches a client on gw2
go run loadtest/catchup_check.go   # a stroke drawn on gw1 replays to a new client on gw2
```

Kubernetes on kind (needs Docker, kind and kubectl). 3 nodes, 3 server replicas,
Redis and Postgres:

```bash
make kind-up        # create the cluster, build and load the image, deploy
make k8s-forward    # http://localhost:8080
make kind-down
```

To run it on a real server with HTTPS, see [deploy/prod](deploy/prod/README.md).

## Tests

```bash
make check    # gofmt, go vet, go test -race, web typecheck and build
```

CI runs the same thing, checks that the generated GraphQL code matches the schema,
and runs both cross server scripts against the docker compose setup.

To load test:

```bash
make loadtest CONNS=500                          # against docker compose
make kind-up && make k8s-loadtest CONNS=500      # k6 running inside the cluster
```

## How it works

Every server holds WebSocket clients and a map of which board each one is on. Any
server can serve any board, so there are no sticky sessions.

Edits are small JSON messages. An `add` carries a whole object with its id, an
`erase` carries ids, and a `clear` wipes the board. Clients replace objects by id,
so getting the same `add` twice never makes a copy, and moving a shape is just
another `add` with the same id. The servers never look inside a drawing message
beyond checking it's well formed.

Postgres keeps a log of every edit, but off the hot path. The server that got the
edit queues it, and a background writer saves them in batches every 200 ms or 500
edits. A new client replays the board's log in order. Cursors never get saved.

Live drawing goes over raw WebSocket. Listing, creating and deleting boards goes
through a small GraphQL API, built as a federation subgraph so it can plug into
the same supergraph as my other projects.

There's more in [ARCHITECTURE.md](ARCHITECTURE.md) (diagrams),
[DECISIONS.md](DECISIONS.md) (tradeoffs), [GRAPHQL.md](GRAPHQL.md) and
[DESIGN.md](DESIGN.md).

## What's not done

If two people move the same shape at the same moment from different servers, they
can see different results until a reload. Each client keeps whatever version
arrived last. Merging those per object is the next thing I'd build.

Delivery is best effort. A client that falls behind misses some messages instead
of slowing the board down for everyone, and the database writer drops edits if its
queue fills up.

There are no accounts, so anyone with a board link can draw on it or clear it.
The server limits how much damage one client can do (it checks the origin,
message size and shape, rate limits each connection, caps connections per IP, and
needs an admin token to delete a board). Those limits are kept per server, so two
servers allow twice the budget. More in [SECURITY.md](SECURITY.md).

There are no snapshots yet, so a late joiner replays the whole log, including
every old position of a shape that moved.

## License

MIT. See [LICENSE](LICENSE).
