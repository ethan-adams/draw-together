package gql

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ethan-adams/draw-together/internal/store"
)

type gqlResp struct {
	Data   map[string]json.RawMessage `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

func post(t *testing.T, h http.Handler, query string, vars map[string]any, token, ip string) gqlResp {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	r := httptest.NewRequest("POST", "/graphql", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if ip == "" {
		ip = "192.0.2.1"
	}
	r.RemoteAddr = ip + ":1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	var out gqlResp
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("bad response %q: %v", rec.Body.String(), err)
	}
	return out
}

const (
	createQ = `mutation($t: String!) { createBoard(title: $t) { id } }`
	deleteQ = `mutation($id: ID!) { deleteBoard(id: $id) }`
)

func createBoard(t *testing.T, h http.Handler, title string) string {
	t.Helper()
	out := post(t, h, createQ, map[string]any{"t": title}, "", "")
	if len(out.Errors) > 0 {
		t.Fatalf("createBoard: %s", out.Errors[0].Message)
	}
	var b struct{ ID string }
	_ = json.Unmarshal(out.Data["createBoard"], &b)
	return b.ID
}

func TestDeleteBoardNeedsAdminToken(t *testing.T) {
	reg := store.NewMemory()
	h := NewServer(reg, Options{AdminToken: "s3cret"})
	id := createBoard(t, h, "Keep me")

	for _, tok := range []string{"", "wrong", "s3cret-plus"} {
		out := post(t, h, deleteQ, map[string]any{"id": id}, tok, "")
		if len(out.Errors) == 0 {
			t.Fatalf("token %q: deleteBoard succeeded, want refused", tok)
		}
	}
	if b, _ := reg.GetBoard(t.Context(), id); b == nil {
		t.Fatal("board was deleted without the admin token")
	}

	out := post(t, h, deleteQ, map[string]any{"id": id}, "s3cret", "")
	if len(out.Errors) > 0 {
		t.Fatalf("with the admin token: %s", out.Errors[0].Message)
	}
	if b, _ := reg.GetBoard(t.Context(), id); b != nil {
		t.Fatal("board still exists after an authorized delete")
	}
}

func TestDeleteBoardDisabledWithoutConfiguredToken(t *testing.T) {
	reg := store.NewMemory()
	h := NewServer(reg, Options{}) // no ADMIN_TOKEN
	id := createBoard(t, h, "Keep me")
	// An empty configured token must not match an empty or missing header.
	for _, tok := range []string{"", " "} {
		if out := post(t, h, deleteQ, map[string]any{"id": id}, tok, ""); len(out.Errors) == 0 {
			t.Fatalf("token %q: delete allowed with no admin token configured", tok)
		}
	}
}

func TestCreateBoardRateLimitedPerIP(t *testing.T) {
	h := NewServer(store.NewMemory(), Options{})
	for i := 0; i < createBurst; i++ {
		if out := post(t, h, createQ, map[string]any{"t": "b"}, "", "198.51.100.7"); len(out.Errors) > 0 {
			t.Fatalf("create %d inside the burst failed: %s", i+1, out.Errors[0].Message)
		}
	}
	if out := post(t, h, createQ, map[string]any{"t": "b"}, "", "198.51.100.7"); len(out.Errors) == 0 {
		t.Fatal("create past the burst succeeded")
	}
	if out := post(t, h, createQ, map[string]any{"t": "b"}, "", "198.51.100.8"); len(out.Errors) > 0 {
		t.Fatal("a different IP was limited by the first one's bucket")
	}
}

func TestCreateBoardTitleLength(t *testing.T) {
	h := NewServer(store.NewMemory(), Options{})
	for _, title := range []string{"", "   ", strings.Repeat("é", maxTitleLength+1)} {
		if out := post(t, h, createQ, map[string]any{"t": title}, "", ""); len(out.Errors) == 0 {
			t.Fatalf("title of %d runes was accepted", len([]rune(title)))
		}
	}
	createBoard(t, h, strings.Repeat("é", maxTitleLength)) // exactly at the limit
}

func TestIntrospectionCanBeTurnedOff(t *testing.T) {
	q := `{ __schema { queryType { name } } }`
	on := post(t, NewServer(store.NewMemory(), Options{Introspection: true}), q, nil, "", "")
	if len(on.Errors) > 0 {
		t.Fatalf("introspection on: %s", on.Errors[0].Message)
	}
	off := post(t, NewServer(store.NewMemory(), Options{Introspection: false}), q, nil, "", "")
	if len(off.Errors) == 0 {
		t.Fatal("introspection off: __schema still answered")
	}
}
