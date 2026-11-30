# Decisions

Short records of the tradeoffs that actually shaped Draw.

## ADR 1: The hub is a content-agnostic byte relay

**Decision:** the gateway moves opaque payloads between clients on a board. Fan-out never
parses the drawing protocol. (Since ADR 6, each inbound message is decoded once at the edge
to validate it; what goes onto Redis and to peers is still the original bytes.)

**Why:** the fan-out is the hot path. Keeping it a plain "deliver these bytes to this board"
means (a) the CPU cost per message is buffer copies, not JSON parsing, and (b) swapping
in-process delivery for Redis pub/sub is a drop-in. Publishing bytes to a channel is the
same operation. Semantics (add/erase/clear/cursor) live in the client. The persistence layer
reads only each op's `type` field to decide what to store; the relay reads nothing.

## ADR 2: Best-effort delivery on the hot path

**Decision:** if a client's send buffer is full, drop the frame instead of blocking the board.

**Why:** Draw values freshness over guaranteed delivery. Each `add` carries the whole object,
so a later edit to the same object repairs a missed one; a client that missed a new object
gets it the next time it loads the board and replays the log. Blocking every fast client to
wait on one slow one is the worse failure. The cost is documented, not hidden: the drop is
where reliability would otherwise go.

## ADR 3: GraphQL for the cold path, raw WebSocket for the hot path

**Decision:** two transports. GraphQL for listing, creating, and deleting boards; raw
WebSocket for cursors, objects, and erases.

**Why:** cursors move at pointer speed, tens of messages per second per client. Pushing that
through GraphQL subscriptions pays query-plan and envelope overhead on every frame for no
benefit; there's nothing to select, it's a firehose of tiny fixed-shape ops. GraphQL earns its
keep on the requests that are infrequent, typed, and worth caching. Using the right tool for
each path is the point, and it's a more honest signal than forcing one transport to do both.

## ADR 4: Redis pub/sub for cross-node fan-out

**Decision:** nodes coordinate through Redis pub/sub rather than node-to-node connections or a
sticky load balancer.

**Why:** it keeps nodes stateless and interchangeable, the property that makes horizontal
scale work. A client can land on any node; the node subscribes to the board's channel and gets
every edit. Tradeoff: Redis is a shared dependency, a single point of failure in this setup,
and a scaling axis of its own (channels, throughput). In the published load test the 2-CPU VM
ran out of CPU first, so Redis on its own was not measured.

Three details make it behave:

- **Publish local-first, then Redis.** A node delivers a message to its own clients
  immediately, then publishes it for the others. Same-node peers don't pay a Redis round trip.
- **Skip your own echo.** Every frame is tagged with the origin node's id; a node ignores the
  frames it published itself, so nothing is delivered twice.
- **Subscribe only to boards you host.** Subscriptions are ref-counted: a node listens to a
  board's channel while it has clients there and drops it when the last one leaves. A node never
  carries traffic for boards it isn't serving. Without that, "just subscribe to everything"
  would quietly cap how far it scales.

## ADR 5: Persistence lives off the hot path

**Decision:** store durable ops (strokes, clears, not cursors) in Postgres, but never write on
the request path. A recorder enqueues; a single background writer batches inserts. A client
joining late replays the board's ops from Postgres, so catch-up works on any node.

**Why:** the drawing path handles many messages per second per client; a synchronous database
write per stroke would gate throughput and pollute the load-test latency numbers. Batching turns
a flood of tiny inserts into a few array inserts. The writer sheds under overload rather than
blocking a client: the same best-effort stance as delivery. The cost is that a dropped op is
missing from the log, so a late joiner will not see it (a later edit to the same object
restores it). The origin node is the only one that records (remote copies arrive via the
broadcaster, which doesn't persist), so each op is stored at most once, never twice. Cursors are presence, not
history, so they're never written. Compaction (folding the op log into periodic snapshots) is the
next optimization once boards get long. The interface already hides it from callers.

## ADR 6: Validate and rate limit at the edge, drop instead of disconnect

**Decision:** before a node relays or records an inbound WebSocket message, it checks the
message (known type, string lengths, stroke points, erase ids, 512 KiB max) and charges it
to one of two per-connection token buckets: one for cursors, one for board edits, so a flood
of cursor moves can never cost a real edit its place. A message that fails either check is
dropped and counted, and the socket stays open. Board creation is limited per client IP,
and deleting a board needs an admin token.

**Why:** Draw has no accounts, so the server is the only place to stop one client from
bloating the op log or flooding a board. Decoding each message once costs some CPU on the
hot path, which ADR 1 avoided; the load-test numbers in `loadtest/RESULTS.md` were measured
before this change. Dropping instead of disconnecting matches ADR 2: a well-behaved client
that briefly bursts loses a few frames, not its session. The limits live in memory on each
node, so with N nodes a client that spreads its traffic gets N times the budget. A shared
limit (in Redis) would close that gap at the cost of a round trip per check.

