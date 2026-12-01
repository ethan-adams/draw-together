package gql

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethan-adams/draw-together/internal/store"
)

// countingRegistry counts the store reads a request causes.
type countingRegistry struct {
	store.BoardRegistry
	lists, gets atomic.Int64
}

func (c *countingRegistry) ListBoards(ctx context.Context) ([]store.BoardInfo, error) {
	c.lists.Add(1)
	return c.BoardRegistry.ListBoards(ctx)
}

func (c *countingRegistry) GetBoard(ctx context.Context, id string) (*store.BoardInfo, error) {
	c.gets.Add(1)
	return c.BoardRegistry.GetBoard(ctx, id)
}

func rawPost(h http.Handler, body, ip string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/graphql", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.RemoteAddr = ip + ":1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// The whole body is read into memory before it is parsed, so it needs a cap.
func TestOversizedBodyIsRefused(t *testing.T) {
	reg := &countingRegistry{BoardRegistry: store.NewMemory()}
	h := NewServer(reg, Options{})
	body := `{"query":"{ boards { id } }","variables":{"pad":"` + strings.Repeat("x", 1<<20) + `"}}`
	rec := rawPost(h, body, "192.0.2.1")
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("1 MiB body: status %d, want 413", rec.Code)
	}
	if reg.lists.Load() != 0 {
		t.Fatal("an oversized request was executed")
	}
}

// Aliases let one request ask for the same expensive field many times.
func TestAliasedListQueryIsRefused(t *testing.T) {
	reg := &countingRegistry{BoardRegistry: store.NewMemory()}
	h := NewServer(reg, Options{})
	var q strings.Builder
	q.WriteString("{")
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&q, " a%d: boards { id }", i)
	}
	q.WriteString(" }")
	out := post(t, h, q.String(), nil, "", "")
	if len(out.Errors) == 0 {
		t.Fatal("a query listing boards 300 times was accepted")
	}
	if n := reg.lists.Load(); n != 0 {
		t.Fatalf("the store was listed %d times, want 0", n)
	}
}

// The federation _entities field takes a list. Each item is a board lookup.
func TestEntitiesListIsCostedPerItem(t *testing.T) {
	reg := &countingRegistry{BoardRegistry: store.NewMemory()}
	h := NewServer(reg, Options{})
	reps := strings.TrimSuffix(strings.Repeat(`{__typename: "Board", id: "x"},`, 500), ",")
	out := post(t, h, `{ _entities(representations: [`+reps+`]) { ... on Board { id } } }`, nil, "", "")
	if len(out.Errors) == 0 {
		t.Fatal("a query looking up 500 entities was accepted")
	}
	if n := reg.gets.Load(); n != 0 {
		t.Fatalf("the store was read %d times, want 0", n)
	}

	// A handful still works.
	out = post(t, h, `{ _entities(representations: [{__typename: "Board", id: "x"}]) { ... on Board { id } } }`, nil, "", "")
	if len(out.Errors) != 0 {
		t.Fatalf("a single entity lookup failed: %s", out.Errors[0].Message)
	}
}

// Listing boards reads the op log. Repeat requests share one read for a moment.
func TestBoardListIsSharedBetweenRequests(t *testing.T) {
	reg := &countingRegistry{BoardRegistry: store.NewMemory()}
	h := NewServer(reg, Options{})
	for i := 0; i < 20; i++ {
		out := post(t, h, `{ boards { id } }`, nil, "", fmt.Sprintf("192.0.2.%d", i+1))
		if len(out.Errors) != 0 {
			t.Fatalf("list: %s", out.Errors[0].Message)
		}
	}
	if n := reg.lists.Load(); n != 1 {
		t.Fatalf("20 requests listed the store %d times, want 1", n)
	}

	// A new board shows up at once, not after the shared copy expires.
	id := createBoard(t, h, "Fresh")
	out := post(t, h, `{ boards { id } }`, nil, "", "")
	if !strings.Contains(string(out.Data["boards"]), id) {
		t.Fatalf("new board %s missing from %s", id, out.Data["boards"])
	}
}

func TestRequestsAreRateLimitedPerClient(t *testing.T) {
	h := NewServer(store.NewMemory(), Options{})
	limited := 0
	for i := 0; i < 200; i++ {
		if rawPost(h, `{"query":"{ __typename }"}`, "192.0.2.1").Code == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited == 0 {
		t.Fatal("200 requests in a row from one address were all served")
	}
	if code := rawPost(h, `{"query":"{ __typename }"}`, "192.0.2.2").Code; code != http.StatusOK {
		t.Fatalf("another address got status %d, want 200", code)
	}
}

// createBoard's limit is per client. A client with an IPv6 /64 is one client.
func TestCreateBoardLimitCountsAnIPv6Slash64Once(t *testing.T) {
	h := NewServer(store.NewMemory(), Options{})
	refused := 0
	for i := 0; i < createBurst+3; i++ {
		out := post(t, h, createQ, map[string]any{"t": "x"}, "", fmt.Sprintf("[2001:db8:1:2::%x]", i+1))
		if len(out.Errors) > 0 {
			refused++
		}
	}
	if refused != 3 {
		t.Fatalf("%d creates refused across one /64, want 3", refused)
	}
}

// Held from the earlier hardening: with introspection off, the federation
// _service field does not hand out the schema either.
func TestServiceSDLIsHiddenWithoutIntrospection(t *testing.T) {
	h := NewServer(store.NewMemory(), Options{Introspection: false})
	out := post(t, h, `{ _service { sdl } }`, nil, "", "")
	if len(out.Errors) == 0 {
		t.Fatalf("schema was returned: %s", out.Data["_service"])
	}
	out = post(t, h, `{ __schema { types { name } } }`, nil, "", "")
	if len(out.Errors) == 0 {
		t.Fatal("introspection was allowed")
	}
}
