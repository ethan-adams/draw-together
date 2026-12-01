package hub

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/ethan-adams/draw-together/internal/httpx"
	"github.com/ethan-adams/draw-together/internal/protocol"
	"github.com/gorilla/websocket"
)

const (
	writeWait  = 10 * time.Second
	pongWait   = 60 * time.Second
	pingPeriod = (pongWait * 9) / 10
	sendBuffer = 256
)

// Inbound rate limits, per connection. Two buckets so a burst of cursor moves
// can never starve a real edit.
//
// Cursors: the client sends one per pointer move, about one per display frame.
// 60 per second keeps cursors smooth; extra frames on a faster display are
// dropped, and peers only see the latest position anyway.
//
// Durable ops: the client sends one when a pointer is released, so a person
// makes a few per second at most. Each op costs 1 token plus 1 per 16 KiB, so a
// big stroke costs more than a click: about 10 ops and roughly 160 KiB per
// second sustained, with room for a burst.
const (
	cursorRate   = 60
	cursorBurst  = 120
	durableRate  = 10
	durableBurst = 60
	durableUnit  = 16 << 10
)

// Inbound byte budget, per connection, charged before a message is parsed.
// The two limits above only drop messages, and a dropped message has already
// been read and decoded, so on their own they let a client keep the server
// busy with junk forever. A connection that goes over this budget is closed.
//
// Each message costs its size plus a flat inboundOverhead, so a stream of
// empty frames runs out too. The burst fits a few of the largest strokes; the
// rate is well above what the durable limit lets through.
const (
	inboundRate     = 256 << 10
	inboundBurst    = 2 << 20
	inboundOverhead = 128
)

var errForgedCursor = errors.New("cursor names another client")

// Client is one WebSocket connection bound to a single board.
type Client struct {
	id      string
	boardID string
	ip      string
	hub     *Hub
	conn    *websocket.Conn
	send    chan []byte
	done    chan struct{} // closed when writePump exits

	inbound *httpx.Bucket
	cursors *httpx.Bucket
	durable *httpx.Bucket
	limited int // messages dropped by a rate limit
	invalid int // messages dropped by validation
}

// ServeWS upgrades an HTTP request to a WebSocket and registers the client on
// the board named by the ?board= query parameter (default "default").
func (h *Hub) ServeWS(w http.ResponseWriter, r *http.Request) {
	boardID := r.URL.Query().Get("board")
	if boardID == "" {
		boardID = "default"
	}
	if !protocol.ValidBoardID(boardID) {
		http.Error(w, "invalid board id", http.StatusBadRequest)
		return
	}

	ip := httpx.LimitKey(httpx.ClientIP(r, h.TrustProxy))
	if status := h.reserveIP(ip); status != 0 {
		http.Error(w, "too many connections", status)
		return
	}

	upgrader := websocket.Upgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 4096,
		CheckOrigin:     h.CheckOrigin,
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		h.releaseIP(ip)
		return // Upgrade already wrote an error response (403 for a bad origin).
	}

	c := &Client{
		id:      newID(),
		boardID: boardID,
		ip:      ip,
		hub:     h,
		conn:    conn,
		send:    make(chan []byte, sendBuffer),
		done:    make(chan struct{}),
		inbound: httpx.NewBucket(inboundRate, inboundBurst),
		cursors: httpx.NewBucket(cursorRate, cursorBurst),
		durable: httpx.NewBucket(durableRate, durableBurst),
	}
	h.pumps.Add(1) // released when readPump exits
	h.add(c)

	// Start the writer first so the sends below can't deadlock on the buffer,
	// even when a busy board replays more ops than the send channel holds.
	go c.writePump()

	// Tell the client the id it was assigned (so it can ignore its own echoes)
	// and which node served it (handy for demos).
	hello, _ := json.Marshal(map[string]string{
		"type":     "hello",
		"clientId": c.id,
		"node":     h.NodeName,
	})
	c.send <- hello

	// Replay the current board so a late joiner, on any node, sees the drawing
	// immediately instead of a blank canvas. The writer stops when the client
	// goes away or stops reading; give up then, or this send would block for
	// good and the client would never be removed.
replay:
	for _, op := range h.Catchup(c.boardID) {
		select {
		case c.send <- op:
		case <-c.done:
			break replay
		}
	}

	// Always start the reader: it is what removes the client when the socket
	// ends, including a socket the writer has already closed.
	go c.readPump()
}

// readPump relays inbound frames to the rest of the board until the socket
// closes, then removes the client.
func (c *Client) readPump() {
	defer func() {
		defer c.hub.pumps.Done()
		c.hub.remove(c)
		c.hub.releaseIP(c.ip)
		_ = c.conn.Close()
		if c.limited > 0 || c.invalid > 0 {
			log.Printf("client %s on %s: dropped %d rate-limited and %d invalid messages",
				c.id, c.boardID, c.limited, c.invalid)
		}
	}()

	c.conn.SetReadLimit(protocol.MaxMessageBytes)
	_ = c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		return c.conn.SetReadDeadline(time.Now().Add(pongWait))
	})

	for {
		_, msg, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		now := time.Now()
		if !c.inbound.Allow(now, float64(len(msg)+inboundOverhead)) {
			log.Printf("client %s on %s: closed, sent too much data", c.id, c.boardID)
			c.closeWith(websocket.ClosePolicyViolation, "too much data")
			return
		}
		if c.admit(msg, now) {
			c.hub.Publish(c.boardID, c.id, msg)
		}
	}
}

// admit validates msg and charges it to the right rate limit. A message that
// fails either check is dropped without closing the socket, the same
// best-effort stance as delivery.
func (c *Client) admit(msg []byte, now time.Time) bool {
	kind, clientID, err := protocol.Inspect(msg)
	// A cursor names its sender, and peers show one collaborator per name.
	// It may only name this connection (or nobody, before hello arrives).
	if err == nil && kind == protocol.Transient && clientID != "" && clientID != c.id {
		err = errForgedCursor
	}
	if err != nil {
		c.invalid++
		return false
	}
	ok := false
	if kind == protocol.Transient {
		ok = c.cursors.Allow(now, 1)
	} else {
		ok = c.durable.Allow(now, 1+float64(len(msg)/durableUnit))
	}
	if !ok {
		c.limited++
	}
	return ok
}

// writePump drains the send channel to the socket and keeps the connection
// alive with periodic pings.
func (c *Client) writePump() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		_ = c.conn.Close()
		close(c.done)
	}()

	for {
		select {
		case msg, ok := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				_ = c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

// closeGoingAway sends a "going away" close frame and closes the socket, which
// ends both pumps. WriteControl is safe to call alongside writePump.
func (c *Client) closeGoingAway() {
	c.closeWith(websocket.CloseGoingAway, "server restarting")
}

// closeWith sends a close frame with code and reason, then closes the socket.
func (c *Client) closeWith(code int, reason string) {
	msg := websocket.FormatCloseMessage(code, reason)
	_ = c.conn.WriteControl(websocket.CloseMessage, msg, time.Now().Add(time.Second))
	_ = c.conn.Close()
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
