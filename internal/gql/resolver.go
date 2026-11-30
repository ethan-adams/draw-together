package gql

// Resolver is the dependency-injection root for the subgraph. It holds the
// board registry the resolvers read and write through, plus the guards on the
// two mutations.

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"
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
}

// NewServer builds the GraphQL HTTP handler for the boards subgraph.
func NewServer(reg store.BoardRegistry, opt Options) http.Handler {
	r := &Resolver{
		Reg:         reg,
		AdminToken:  opt.AdminToken,
		CreateLimit: httpx.NewKeyedLimiter(createPerMin/60.0, createBurst),
		Now:         time.Now,
	}
	srv := handler.New(NewExecutableSchema(Config{Resolvers: r}))
	srv.AddTransport(transport.Options{})
	srv.AddTransport(transport.GET{})
	srv.AddTransport(transport.POST{})
	if opt.Introspection {
		srv.Use(extension.Introspection{}) // lets tools + the router discover the schema
	}
	return withRequestInfo(srv, opt.TrustProxy)
}

type ctxKey struct{}

type requestInfo struct {
	ip    string
	token string
}

// withRequestInfo puts the client IP and any bearer token on the context, so
// resolvers can rate limit and authorize without seeing the raw request.
func withRequestInfo(next http.Handler, trustProxy bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := requestInfo{ip: httpx.ClientIP(r, trustProxy)}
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
