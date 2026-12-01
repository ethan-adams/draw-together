package hub

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// bigRecorder replays a fixed, large history to every joining client.
type bigRecorder struct{ ops [][]byte }

func (bigRecorder) Record(string, []byte)     {}
func (b bigRecorder) Catchup(string) [][]byte { return b.ops }

func (h *Hub) ipSlots() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	n := 0
	for _, c := range h.perIP {
		n += c
	}
	return n
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// A client that leaves in the middle of the history replay must not strand its
// connection slot, its board entry, or the goroutine doing the replay.
func TestCatchupReleasesClientThatLeavesMidReplay(t *testing.T) {
	op := []byte(`{"type":"draw","pad":"` + string(bytes.Repeat([]byte("x"), 16<<10)) + `"}`)
	ops := make([][]byte, 4000)
	for i := range ops {
		ops[i] = op
	}
	h := New()
	h.MaxConnsPerIP = 3
	h.SetRecorder(bigRecorder{ops: ops})
	srv := httptest.NewServer(http.HandlerFunc(h.ServeWS))
	defer srv.Close()

	for i := 0; i < 3; i++ {
		c, _, err := websocket.DefaultDialer.Dial(wsURL(srv, "busy"), nil)
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		_ = c.UnderlyingConn().Close() // vanish without reading the replay
	}

	waitFor(t, "the board to empty", func() bool { return h.CountBoard("busy") == 0 })
	waitFor(t, "the per-IP slots to free", func() bool { return h.ipSlots() == 0 })
}

// A client that floods the socket with junk is disconnected instead of being
// parsed forever.
func TestFloodingClientIsDisconnected(t *testing.T) {
	h := New()
	srv := httptest.NewServer(http.HandlerFunc(h.ServeWS))
	defer srv.Close()
	c, _ := dial(t, wsURL(srv, "b"), "")
	if c == nil {
		t.Fatal("dial failed")
	}
	junk := bytes.Repeat([]byte("x"), 64<<10)
	go func() {
		for i := 0; i < 200; i++ { // about 12 MiB, sent as fast as it goes
			if c.WriteMessage(websocket.TextMessage, junk) != nil {
				return
			}
		}
	}()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		_, _, err := c.ReadMessage()
		if err == nil {
			continue // hello
		}
		if websocket.IsCloseError(err, websocket.ClosePolicyViolation) {
			return
		}
		t.Fatalf("flooding client was not closed for policy violation: %v", err)
	}
}

// A cursor message may only speak for the connection that sent it. Otherwise
// one socket can fill every peer's screen with made-up collaborators.
func TestCursorCannotClaimAnotherClientID(t *testing.T) {
	h := New()
	srv := httptest.NewServer(http.HandlerFunc(h.ServeWS))
	defer srv.Close()
	a, _ := dial(t, wsURL(srv, "b"), "")
	b, _ := dial(t, wsURL(srv, "b"), "")
	if a == nil || b == nil {
		t.Fatal("dial failed")
	}
	_, hello, err := a.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	var own string
	if _, err := fmt.Sscanf(string(hello[bytes.Index(hello, []byte(`"clientId":"`)):]), `"clientId":"%16s`, &own); err != nil {
		t.Fatalf("no client id in hello %s: %v", hello, err)
	}
	if _, _, err := b.ReadMessage(); err != nil { // b's hello
		t.Fatal(err)
	}

	forged := `{"type":"cursor","clientId":"somebody-else","x":1,"y":2,"name":"n","color":"#fff"}`
	honest := `{"type":"cursor","clientId":"` + own + `","x":1,"y":2,"name":"n","color":"#fff"}`
	_ = a.WriteMessage(websocket.TextMessage, []byte(forged))
	_ = a.WriteMessage(websocket.TextMessage, []byte(honest))

	_ = b.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, got, err := b.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != honest {
		t.Fatalf("peer received %s, want only the honest cursor", got)
	}
}

// Many addresses together must not be able to open sockets without end.
func TestServeWSTotalCap(t *testing.T) {
	h := New()
	h.MaxConns = 2
	srv := httptest.NewServer(http.HandlerFunc(h.ServeWS))
	defer srv.Close()

	a, _ := dial(t, wsURL(srv, "b"), "")
	b, _ := dial(t, wsURL(srv, "b"), "")
	if a == nil || b == nil {
		t.Fatal("connections under the cap were refused")
	}
	if _, status := dial(t, wsURL(srv, "b"), ""); status != http.StatusServiceUnavailable {
		t.Fatalf("third connection: status %d, want 503", status)
	}
	_ = a.Close()
	waitFor(t, "a slot to free", func() bool {
		c, _ := dial(t, wsURL(srv, "b"), "")
		return c != nil
	})
}

// One IPv6 customer holds a whole /64 and can use a new address per socket.
// The per-IP cap has to count the /64, not each address.
func TestServeWSPerIPCapCountsAnIPv6Slash64Once(t *testing.T) {
	h := New()
	h.MaxConnsPerIP = 2
	h.TrustProxy = true
	srv := httptest.NewServer(http.HandlerFunc(h.ServeWS))
	defer srv.Close()

	from := func(ip string) (*websocket.Conn, int) {
		c, resp, err := websocket.DefaultDialer.Dial(wsURL(srv, "b"), http.Header{"X-Forwarded-For": {ip}})
		if err != nil {
			return nil, resp.StatusCode
		}
		t.Cleanup(func() { _ = c.Close() })
		return c, resp.StatusCode
	}
	if c, _ := from("2001:db8:1:2::1"); c == nil {
		t.Fatal("first socket refused")
	}
	if c, _ := from("2001:db8:1:2::2"); c == nil {
		t.Fatal("second socket refused")
	}
	if _, status := from("2001:db8:1:2:aaaa:bbbb:cccc:dddd"); status != http.StatusTooManyRequests {
		t.Fatalf("third address in the same /64: status %d, want 429", status)
	}
	if c, _ := from("2001:db8:1:3::1"); c == nil {
		t.Fatal("a different /64 was refused")
	}
}
