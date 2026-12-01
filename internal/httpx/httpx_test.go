package httpx

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func TestBucketBurstThenRefill(t *testing.T) {
	b := NewBucket(10, 3) // 10 tokens/s, capacity 3
	for i := 0; i < 3; i++ {
		if !b.Allow(t0, 1) {
			t.Fatalf("call %d inside the burst was refused", i+1)
		}
	}
	if b.Allow(t0, 1) {
		t.Fatal("call past the burst was allowed")
	}
	// 100ms at 10/s refills exactly one token.
	if !b.Allow(t0.Add(100*time.Millisecond), 1) {
		t.Fatal("refilled token was refused")
	}
	if b.Allow(t0.Add(100*time.Millisecond), 1) {
		t.Fatal("only one token should have refilled")
	}
}

func TestBucketNeverExceedsBurst(t *testing.T) {
	b := NewBucket(10, 2)
	later := t0.Add(time.Hour) // would be 36,000 tokens without the cap
	b.Allow(t0, 0)
	if !b.Allow(later, 2) || b.Allow(later, 1) {
		t.Fatal("bucket should hold at most its burst")
	}
}

func TestBucketCostAndRefusalSpendsNothing(t *testing.T) {
	b := NewBucket(1, 5)
	if b.Allow(t0, 6) {
		t.Fatal("cost above capacity must be refused")
	}
	if !b.Allow(t0, 5) {
		t.Fatal("a refused call must not spend tokens")
	}
}

func TestKeyedLimiterIsPerKey(t *testing.T) {
	l := NewKeyedLimiter(1.0/60, 2) // 1 a minute, burst 2
	if !l.Allow("a", t0) || !l.Allow("a", t0) {
		t.Fatal("burst for a refused")
	}
	if l.Allow("a", t0) {
		t.Fatal("a past its burst was allowed")
	}
	if !l.Allow("b", t0) {
		t.Fatal("b must not share a's bucket")
	}
	if !l.Allow("a", t0.Add(61*time.Second)) {
		t.Fatal("a should have one token back after a minute")
	}
}

func TestKeyedLimiterForgetsIdleKeys(t *testing.T) {
	l := NewKeyedLimiter(1, 2)
	l.Allow("a", t0)
	l.Allow("b", t0.Add(2*time.Minute)) // triggers a sweep; a has been idle
	if _, ok := l.buckets["a"]; ok {
		t.Fatal("idle, refilled bucket should have been dropped")
	}
}

func originReq(host, origin string) *http.Request {
	r := httptest.NewRequest("GET", "http://"+host+"/ws", nil)
	r.Host = host
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	return r
}

func TestOriginChecker(t *testing.T) {
	check := OriginChecker([]string{"https://draw.example.com", " http://localhost:5173/ "})
	cases := []struct {
		host, origin string
		want         bool
	}{
		{"draw.example.com", "", true},                          // not a browser
		{"draw.example.com", "https://draw.example.com", true},  // same origin
		{"gw1:8080", "https://draw.example.com", true},          // allowlisted, behind a proxy that rewrites Host
		{"localhost:8080", "http://localhost:5173", true},       // allowlisted dev server
		{"localhost:8080", "http://localhost:8080", true},       // same origin
		{"draw.example.com", "https://evil.example.net", false}, // another site
		{"draw.example.com", "https://draw.example.com.evil.net", false},
		{"draw.example.com", "null", false}, // sandboxed iframe or file://
	}
	for _, c := range cases {
		if got := check(originReq(c.host, c.origin)); got != c.want {
			t.Errorf("host %q origin %q: got %v, want %v", c.host, c.origin, got, c.want)
		}
	}
}

func TestClientIP(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.0.0.5:4321"
	r.Header.Set("X-Forwarded-For", "6.6.6.6, 203.0.113.9")

	if got := ClientIP(r, false); got != "10.0.0.5" {
		t.Errorf("untrusted proxy: got %q, want the TCP peer", got)
	}
	// Trusted: the last entry is the one our proxy appended; the first was
	// sent by the client and could be anything.
	if got := ClientIP(r, true); got != "203.0.113.9" {
		t.Errorf("trusted proxy: got %q, want the proxy-appended address", got)
	}
}

func TestLimitKey(t *testing.T) {
	cases := map[string]string{
		"203.0.113.9":                      "203.0.113.9",
		"::ffff:203.0.113.9":               "203.0.113.9",
		"2001:db8:1:2::1":                  "2001:db8:1:2::/64",
		"2001:db8:1:2:aaaa:bbbb:cccc:dddd": "2001:db8:1:2::/64",
		"2001:db8:1:3::1":                  "2001:db8:1:3::/64",
		"fe80::1%eth0":                     "fe80::/64",
		"not an ip":                        "not an ip",
	}
	for in, want := range cases {
		if got := LimitKey(in); got != want {
			t.Errorf("LimitKey(%q) = %q, want %q", in, got, want)
		}
	}
}
