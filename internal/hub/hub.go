// Package hub tracks which clients are on which board on this node and delivers
// messages to them. Moving a message *between* nodes is delegated to a
// Broadcaster, so the same code runs as a single node or as one of many.
package hub

import (
	"context"
	"net/http"
	"sync"

	"github.com/ethan-adams/draw-together/internal/httpx"
)

// Broadcaster moves a board's messages beyond this process.
//
//   - Publish is called for every inbound client message.
//   - BindBoard / UnbindBoard tell the broadcaster when this node starts and
//     stops hosting clients on a board, so it can manage cross-node subscriptions.
//
// The single-node LocalBroadcaster treats Publish as a direct local delivery
// and the bind calls as no-ops.
type Broadcaster interface {
	Publish(boardID, senderID string, payload []byte)
	BindBoard(boardID string)
	UnbindBoard(boardID string)
}

// Recorder persists a board's durable ops (added objects, erases, clears, not
// cursors) and replays them so a client joining late, on any node, sees the
// current drawing.
// Record is called for every inbound message and decides what is worth keeping;
// Catchup returns the ops to replay, in order.
type Recorder interface {
	Record(boardID string, payload []byte)
	Catchup(boardID string) [][]byte
}

type nopRecorder struct{}

func (nopRecorder) Record(string, []byte)   {}
func (nopRecorder) Catchup(string) [][]byte { return nil }

// Hub is the per-node board registry.
type Hub struct {
	// NodeName is a human label for this process (e.g. "gw1"), sent to clients
	// in the hello message so a demo can show which node served them.
	NodeName string

	// CheckOrigin decides which pages may open a socket. New sets it to a
	// same-origin check; main adds the configured allowlist.
	CheckOrigin func(*http.Request) bool
	// TrustProxy makes ClientIP read X-Forwarded-For (set it only behind a
	// proxy that sets that header, such as the bundled Caddy).
	TrustProxy bool
	// MaxConnsPerIP caps concurrent sockets from one client IP (one /64 for
	// IPv6, see httpx.LimitKey). 0 means no cap.
	MaxConnsPerIP int
	// MaxConns caps concurrent sockets on this node, whatever their address,
	// so many addresses together cannot use up memory and file descriptors.
	// 0 means no cap.
	MaxConns int

	mu     sync.RWMutex
	boards map[string]map[*Client]struct{}
	perIP  map[string]int
	conns  int            // sockets counted by reserveIP, all addresses
	pumps  sync.WaitGroup // running readPumps, so shutdown can wait for them
	b      Broadcaster
	rec    Recorder
}

// New returns a Hub that defaults to single-node (local) fan-out and no
// persistence. Call SetBroadcaster / SetRecorder to change either.
func New() *Hub {
	h := &Hub{
		CheckOrigin: httpx.OriginChecker(nil),
		boards:      make(map[string]map[*Client]struct{}),
		perIP:       make(map[string]int),
		rec:         nopRecorder{},
	}
	h.b = NewLocalBroadcaster(h)
	return h
}

// SetBroadcaster swaps the fan-out strategy. Call once at startup, before serving.
func (h *Hub) SetBroadcaster(b Broadcaster) { h.b = b }

// SetRecorder swaps the persistence strategy. Call once at startup, before serving.
func (h *Hub) SetRecorder(r Recorder) { h.rec = r }

func (h *Hub) add(c *Client) {
	h.mu.Lock()
	m := h.boards[c.boardID]
	first := m == nil
	if first {
		m = make(map[*Client]struct{})
		h.boards[c.boardID] = m
	}
	m[c] = struct{}{}
	h.mu.Unlock()

	if first {
		// First client for this board on this node: start listening for it.
		h.b.BindBoard(c.boardID)
	}
}

func (h *Hub) remove(c *Client) {
	h.mu.Lock()
	last := false
	if m := h.boards[c.boardID]; m != nil {
		delete(m, c)
		if len(m) == 0 {
			delete(h.boards, c.boardID)
			last = true
		}
	}
	h.mu.Unlock()

	if last {
		// Last client left: stop carrying traffic for this board.
		h.b.UnbindBoard(c.boardID)
	}
}

// Publish hands an inbound client message to the fan-out layer, then to the
// recorder. Only the node that received the message records it (remote messages
// arrive via the broadcaster, which does not record), so each op is stored once.
func (h *Hub) Publish(boardID, senderID string, payload []byte) {
	h.b.Publish(boardID, senderID, payload)
	h.rec.Record(boardID, payload)
}

// Catchup returns the ops a newly connected client should replay to see the
// current board.
func (h *Hub) Catchup(boardID string) [][]byte { return h.rec.Catchup(boardID) }

// DeliverLocal sends payload to every client this node holds for boardID,
// skipping senderID. The Broadcaster calls this for both local-origin and
// remote-origin messages.
//
// Delivery is best-effort: a client whose send buffer is full is skipped rather
// than blocked on. Draw favors fresh state over guaranteed delivery. See
// DECISIONS.md.
func (h *Hub) DeliverLocal(boardID, senderID string, payload []byte) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.boards[boardID] {
		if c.id == senderID {
			continue
		}
		select {
		case c.send <- payload:
		default:
			// Slow consumer: drop this frame rather than stall the board.
		}
	}
}

// reserveIP counts one more socket for ip. It returns an HTTP status instead
// (429 or 503) if that would go over MaxConnsPerIP or MaxConns, and 0 when the
// socket is counted. Every 0 result must be paired with releaseIP.
func (h *Hub) reserveIP(ip string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.MaxConns > 0 && h.conns >= h.MaxConns {
		return http.StatusServiceUnavailable
	}
	if h.MaxConnsPerIP > 0 && h.perIP[ip] >= h.MaxConnsPerIP {
		return http.StatusTooManyRequests
	}
	h.perIP[ip]++
	h.conns++
	return 0
}

func (h *Hub) releaseIP(ip string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.conns--
	if h.perIP[ip] <= 1 {
		delete(h.perIP, ip)
	} else {
		h.perIP[ip]--
	}
}

// CloseAll tells every connected client this node is going away, closes the
// sockets, and waits (until ctx ends) for their read loops to exit, so nothing
// is still being recorded afterwards. Clients reconnect through the load
// balancer to another node and replay the board from the op log. Used on
// shutdown.
func (h *Hub) CloseAll(ctx context.Context) {
	h.mu.RLock()
	var all []*Client
	for _, m := range h.boards {
		for c := range m {
			all = append(all, c)
		}
	}
	h.mu.RUnlock()
	for _, c := range all {
		c.closeGoingAway()
	}

	done := make(chan struct{})
	go func() {
		h.pumps.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// CountBoard returns how many clients this node holds for boardID.
func (h *Hub) CountBoard(boardID string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.boards[boardID])
}
