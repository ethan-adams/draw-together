package gql

// Resolver is the dependency-injection root for the subgraph. It holds the
// board registry the resolvers read and write through, plus the guards on the
// two mutations.

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/extension"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/ethan-adams/draw-together/internal/httpx"
	"github.com/ethan-adams/draw-together/internal/store"
)

// Board creation is limited per client IP: a burst of 5, then 1 a minute.
const (
	createBurst    = 5
	createPerMin   = 1
	maxTitleLength = 80
)

// Limits on a request, whoever sends it. Queries need no token, and each
// board read makes Postgres go through that board's ops, so the work one
// request (and one client) can ask for has to be bounded.
const (
	// The lobby sends a few hundred bytes. gqlgen reads the whole body into
	// memory before parsing it.
	maxBodyBytes = 64 << 10

	// Query cost: 1 per field, plus the surcharges below for the fields that
	// read the store. The lobby's list query costs 15. With introspection on
	// (not production), tools send a large schema query, so the cap is higher.
	maxComplexity      = 50
	maxComplexityTools = 1000
	listCost           = 10
	lookupCost         = 5

	// Requests per client IP: a burst of 40, then 5 a second.
	requestBurst  = 40
	requestPerSec = 5

	// How long requests share one board list.
	boardListTTL = 2 * time.Second
)

// Options configures the GraphQL server.
type Options struct {
	// AdminToken guards deleteBoard. Empty disables deletion entirely.
	AdminToken string
	// Introspection exposes the schema (and the federation _service field).
	// Turn it off in production.
	Introspection bool
	// TrustProxy reads the client IP from X-Forwarded-For (see httpx.ClientIP).
	TrustProxy bool
}

type Resolver struct {
	Reg         store.BoardRegistry
	AdminToken  string
	CreateLimit *httpx.KeyedLimiter
	Now         func() time.Time

	listMu sync.Mutex
	list   []store.BoardInfo
	listAt time.Time
	listOK bool
}

// listBoards returns the board list, read from the store at most once per
// boardListTTL. Callers that arrive during a read wait for it and share the
// result, so a burst of list requests costs one read.
func (r *Resolver) listBoards(ctx context.Context) ([]store.BoardInfo, error) {
	r.listMu.Lock()
	defer r.listMu.Unlock()
	if r.listOK && r.Now().Sub(r.listAt) < boardListTTL {
		return r.list, nil
	}
	bs, err := r.Reg.ListBoards(ctx)
	if err != nil {
		return nil, err
	}
	r.list, r.listAt, r.listOK = bs, r.Now(), true
	return bs, nil
}

// forgetList drops the shared board list after a board is created or deleted.
func (r *Resolver) forgetList() {
	r.listMu.Lock()
	r.listOK = false
	r.listMu.Unlock()
}

// NewServer builds the GraphQL HTTP handler for the boards subgraph.
func NewServer(reg store.BoardRegistry, opt Options) http.Handler {
	r := &Resolver{
		Reg:         reg,
		AdminToken:  opt.AdminToken,
		CreateLimit: httpx.NewKeyedLimiter(createPerMin/60.0, createBurst),
		Now:         time.Now,
	}
	cfg := Config{Resolvers: r}
	cfg.Complexity.Query.Boards = func(child int) int { return listCost + child }
	cfg.Complexity.Query.Board = func(child int, _ string) int { return lookupCost + child }
	cfg.Complexity.Query.__resolve_entities = func(child int, reps []map[string]any) int {
		return (lookupCost + child) * max(1, len(reps)) // one lookup per item
	}

	srv := handler.New(NewExecutableSchema(cfg))
	srv.AddTransport(transport.Options{})
	srv.AddTransport(transport.GET{})
	srv.AddTransport(transport.POST{})
	if opt.Introspection {
		srv.Use(extension.Introspection{}) // lets tools + the router discover the schema
		srv.Use(extension.FixedComplexityLimit(maxComplexityTools))
	} else {
		srv.Use(extension.FixedComplexityLimit(maxComplexity))
	}
	limit := httpx.NewKeyedLimiter(requestPerSec, requestBurst)
	return withRequestInfo(withRequestLimits(srv, limit, r.Now), opt.TrustProxy)
}

// withRequestLimits refuses a request that is too big, or that comes from a
// client that is sending too many, before any of it is read or parsed.
func withRequestLimits(next http.Handler, limit *httpx.KeyedLimiter, now func() time.Time) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !limit.Allow(infoFrom(r.Context()).ip, now()) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		if r.ContentLength > maxBodyBytes {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes) // no declared length
		next.ServeHTTP(w, r)
	})
}

type ctxKey struct{}

type requestInfo struct {
	ip    string // the key per-client limits count against (httpx.LimitKey)
	token string
}

// withRequestInfo puts the client IP and any bearer token on the context, so
// resolvers can rate limit and authorize without seeing the raw request.
func withRequestInfo(next http.Handler, trustProxy bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := requestInfo{ip: httpx.LimitKey(httpx.ClientIP(r, trustProxy))}
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
			info.token = strings.TrimPrefix(auth, "Bearer ")
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, info)))
	})
}

func infoFrom(ctx context.Context) requestInfo {
	info, _ := ctx.Value(ctxKey{}).(requestInfo)
	return info
}

// isAdmin reports whether the request carries the configured admin token.
func (r *Resolver) isAdmin(ctx context.Context) bool {
	if r.AdminToken == "" {
		return false
	}
	got := infoFrom(ctx).token
	return subtle.ConstantTimeCompare([]byte(got), []byte(r.AdminToken)) == 1
}

// toBoard maps a store board to the GraphQL model, rendering times as RFC3339.
func toBoard(b store.BoardInfo) *Board {
	out := &Board{
		ID:          b.ID,
		Title:       b.Title,
		ObjectCount: b.ObjectCount,
		CreatedAt:   b.CreatedAt.UTC().Format(time.RFC3339),
	}
	if b.LastActiveAt != nil {
		s := b.LastActiveAt.UTC().Format(time.RFC3339)
		out.LastActiveAt = &s
	}
	return out
}
