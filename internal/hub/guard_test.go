package hub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ethan-adams/draw-together/internal/httpx"
	"github.com/gorilla/websocket"
)

func wsURL(srv *httptest.Server, board string) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?board=" + board
}

func dial(t *testing.T, url, origin string) (*websocket.Conn, int) {
	t.Helper()
	hdr := http.Header{}
	if origin != "" {
		hdr.Set("Origin", origin)
	}
	c, resp, err := websocket.DefaultDialer.Dial(url, hdr)
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	if err != nil {
		return nil, status
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, status
}

func TestServeWSOriginCheck(t *testing.T) {
	h := New()
	h.CheckOrigin = httpx.OriginChecker([]string{"https://draw.example.com"})
	srv := httptest.NewServer(http.HandlerFunc(h.ServeWS))
	defer srv.Close()

	if _, status := dial(t, wsURL(srv, "b"), "https://evil.example.net"); status != http.StatusForbidden {
		t.Fatalf("foreign origin: status %d, want 403", status)
	}
	if c, _ := dial(t, wsURL(srv, "b"), "https://draw.example.com"); c == nil {
		t.Fatal("allowlisted origin was refused")
	}
	if c, _ := dial(t, wsURL(srv, "b"), ""); c == nil {
		t.Fatal("non-browser client (no Origin) was refused")
	}
}

func TestServeWSRejectsBadBoardID(t *testing.T) {
	h := New()
	srv := httptest.NewServer(http.HandlerFunc(h.ServeWS))
	defer srv.Close()
	if _, status := dial(t, wsURL(srv, "has%20space"), ""); status != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", status)
	}
}

func TestServeWSPerIPCap(t *testing.T) {
	h := New()
	h.MaxConnsPerIP = 2
	srv := httptest.NewServer(http.HandlerFunc(h.ServeWS))
	defer srv.Close()

	a, _ := dial(t, wsURL(srv, "b"), "")
	b, _ := dial(t, wsURL(srv, "b"), "")
	if a == nil || b == nil {
		t.Fatal("connections under the cap were refused")
	}
	if _, status := dial(t, wsURL(srv, "b"), ""); status != http.StatusTooManyRequests {
		t.Fatalf("third connection: status %d, want 429", status)
	}

	// Closing one frees a slot once the server notices.
	_ = a.Close()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if c, _ := dial(t, wsURL(srv, "b"), ""); c != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("slot was not released after a client left")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestAdmitRateLimitsCursorsSeparately(t *testing.T) {
	c := &Client{id: "a"}
	c.cursors = httpx.NewBucket(cursorRate, cursorBurst)
	c.durable = httpx.NewBucket(durableRate, durableBurst)
	now := time.Now()
	cursor := []byte(`{"type":"cursor","clientId":"a","x":1,"y":1,"color":"#000","name":"A"}`)
	add := []byte(`{"type":"add","obj":{"id":"o1","kind":"shape","shape":"rect"}}`)

	for i := 0; i < cursorBurst; i++ {
		if !c.admit(cursor, now) {
			t.Fatalf("cursor %d inside the burst was dropped", i+1)
		}
	}
	if c.admit(cursor, now) {
		t.Fatal("cursor past the burst was admitted")
	}
	// A flood of cursors must not cost a real edit its place.
	if !c.admit(add, now) {
		t.Fatal("durable op was dropped because cursors were rate limited")
	}
	if c.admit([]byte(`{"type":"nope"}`), now) {
		t.Fatal("invalid message was admitted")
	}
	if c.limited != 1 || c.invalid != 1 {
		t.Fatalf("counters: limited=%d invalid=%d, want 1 and 1", c.limited, c.invalid)
	}
}

func TestAdmitChargesBigOpsMore(t *testing.T) {
	c := &Client{durable: httpx.NewBucket(durableRate, durableBurst)}
	now := time.Now()
	// About 160 KiB of points costs 1 + 10 tokens, so a full bucket of 60
	// takes 5 of them, not 60.
	big := []byte(`{"type":"add","obj":{"id":"o1","kind":"stroke","points":[` +
		strings.TrimSuffix(strings.Repeat(`{"x":0,"y":0},`, 160<<10/14), ",") + `]}}`)
	n := 0
	for c.admit(big, now) {
		n++
	}
	if n != durableBurst/11 {
		t.Fatalf("admitted %d big ops from a full bucket, want %d", n, durableBurst/11)
	}
}

func TestCloseAllWaitsForReadLoops(t *testing.T) {
	h := New()
	srv := httptest.NewServer(http.HandlerFunc(h.ServeWS))
	defer srv.Close()
	c, _ := dial(t, wsURL(srv, "b"), "")
	if c == nil {
		t.Fatal("dial failed")
	}
	_, _, _ = c.ReadMessage() // hello

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	h.CloseAll(ctx)
	if ctx.Err() != nil {
		t.Fatal("CloseAll timed out waiting for the read loop")
	}
	if n := h.CountBoard("b"); n != 0 {
		t.Fatalf("board still has %d clients after CloseAll", n)
	}
	_, _, err := c.ReadMessage()
	if !websocket.IsCloseError(err, websocket.CloseGoingAway) {
		t.Fatalf("client saw %v, want a going-away close", err)
	}
}
