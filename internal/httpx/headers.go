package httpx

import "net/http"

// BaseHeaders sets headers that are safe on every response: no MIME sniffing,
// no framing by other sites, and no full URLs leaked in the Referer.
func BaseHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		next.ServeHTTP(w, r)
	})
}

// AppCSP is the Content-Security-Policy for the built React app. Everything it
// loads comes from this origin: the bundle, the stylesheet, and theme.js. The
// favicon is a data: URI. connect-src 'self' covers both /graphql and the
// same-origin WebSocket. React's style={...} props set styles through the DOM,
// which CSP does not block, so style-src needs no 'unsafe-inline'.
const AppCSP = "default-src 'self'; " +
	"script-src 'self'; " +
	"style-src 'self'; " +
	"img-src 'self' data: blob:; " +
	"font-src 'self'; " +
	"connect-src 'self'; " +
	"object-src 'none'; " +
	"base-uri 'self'; " +
	"form-action 'self'; " +
	"frame-ancestors 'none'"

// WithCSP adds csp as the Content-Security-Policy header.
func WithCSP(csp string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", csp)
		next.ServeHTTP(w, r)
	})
}
