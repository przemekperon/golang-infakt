package infakt

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newTestClient creates a client with rate limiting disabled for faster tests.
func newTestClient(apiKey string, opts ...Option) *Client {
	opts = append([]Option{WithRateLimit(0)}, opts...)
	return NewClient(apiKey, opts...)
}

func TestNewClient(t *testing.T) {
	c := NewClient("test-api-key")

	if c.apiKey != "test-api-key" {
		t.Errorf("expected apiKey %q, got %q", "test-api-key", c.apiKey)
	}
	if c.baseURL.String() != defaultBaseURL {
		t.Errorf("expected baseURL %q, got %q", defaultBaseURL, c.baseURL.String())
	}
	if c.userAgent != defaultUserAgent {
		t.Errorf("expected userAgent %q, got %q", defaultUserAgent, c.userAgent)
	}
	if c.rateLimiter == nil {
		t.Error("expected default rate limiter to be set")
	}
}

func TestNewClientWithOptions(t *testing.T) {
	customHTTP := &http.Client{}
	c := NewClient("key",
		WithBaseURL("https://custom.example.com"),
		WithHTTPClient(customHTTP),
		WithUserAgent("custom-agent"),
	)

	if c.baseURL.String() != "https://custom.example.com" {
		t.Errorf("expected baseURL %q, got %q", "https://custom.example.com", c.baseURL.String())
	}
	if c.httpClient == customHTTP || c.httpClient.Transport != customHTTP.Transport ||
		c.httpClient.Timeout != customHTTP.Timeout || c.httpClient.Jar != customHTTP.Jar {
		t.Error("expected a copy preserving custom HTTP client configuration")
	}
	if customHTTP.CheckRedirect != nil {
		t.Error("original HTTP client was modified")
	}
	if c.userAgent != "custom-agent" {
		t.Errorf("expected userAgent %q, got %q", "custom-agent", c.userAgent)
	}
}

func TestWithSandbox(t *testing.T) {
	c := NewClient("key", WithSandbox())
	if c.baseURL.String() != sandboxBaseURL {
		t.Errorf("expected baseURL %q, got %q", sandboxBaseURL, c.baseURL.String())
	}
}

func TestWithRateLimit(t *testing.T) {
	c := NewClient("key", WithRateLimit(500*time.Millisecond))
	if c.rateLimiter == nil {
		t.Error("expected rate limiter to be set")
	}

	c2 := NewClient("key", WithRateLimit(0))
	if c2.rateLimiter != nil {
		t.Error("expected rate limiter to be nil when interval is 0")
	}
}

func TestNewRequest(t *testing.T) {
	c := newTestClient("my-key")

	req, err := c.newRequest(context.Background(), http.MethodGet, "/v3/invoices.json", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := req.Header.Get("X-inFakt-ApiKey"); got != "my-key" {
		t.Errorf("expected X-inFakt-ApiKey %q, got %q", "my-key", got)
	}
	if got := req.Header.Get("Accept"); got != "application/json" {
		t.Errorf("expected Accept %q, got %q", "application/json", got)
	}
	if got := req.Header.Get("User-Agent"); got != defaultUserAgent {
		t.Errorf("expected User-Agent %q, got %q", defaultUserAgent, got)
	}
}

func TestNewRequestWithBody(t *testing.T) {
	c := newTestClient("key")

	body := map[string]string{"name": "test"}
	req, err := c.newRequest(context.Background(), http.MethodPost, "/v3/clients.json", body)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := req.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("expected Content-Type %q, got %q", "application/json", got)
	}
}

func TestDo(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"name":"test"}`))
	}))
	defer ts.Close()

	c := newTestClient("key", WithBaseURL(ts.URL))

	req, err := c.newRequest(context.Background(), http.MethodGet, "/test", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]string
	err = c.do(req, &result)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result["name"] != "test" {
		t.Errorf("expected name %q, got %q", "test", result["name"])
	}
}

func TestDo_RetryOn429(t *testing.T) {
	var attempts int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&attempts, 1)
		if n == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer ts.Close()

	c := newTestClient("key", WithBaseURL(ts.URL))

	req, err := c.newRequest(context.Background(), http.MethodGet, "/test", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]bool
	err = c.do(req, &result)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if atomic.LoadInt32(&attempts) != 2 {
		t.Errorf("expected 2 attempts, got %d", atomic.LoadInt32(&attempts))
	}
	if !result["ok"] {
		t.Error("expected ok=true in response")
	}
}

func TestDo_RetryOnServerError(t *testing.T) {
	var attempts int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&attempts, 1)
		if n < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"internal server error"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"recovered":true}`))
	}))
	defer ts.Close()

	c := newTestClient("key", WithBaseURL(ts.URL))

	req, err := c.newRequest(context.Background(), http.MethodGet, "/test", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var result map[string]bool
	err = c.do(req, &result)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if atomic.LoadInt32(&attempts) != 3 {
		t.Errorf("expected 3 attempts, got %d", atomic.LoadInt32(&attempts))
	}
	if !result["recovered"] {
		t.Error("expected recovered=true in response")
	}
}

func TestErrorResponse_IncludesContext(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not found"}`))
	}))
	defer ts.Close()

	c := newTestClient("key", WithBaseURL(ts.URL))
	req, _ := c.newRequest(context.Background(), http.MethodGet, "/v3/invoices/999.json", nil)
	err := c.do(req, nil)

	if err == nil {
		t.Fatal("expected error, got nil")
	}

	errMsg := err.Error()
	if !strings.Contains(errMsg, "GET") {
		t.Errorf("expected error to contain method, got: %s", errMsg)
	}
	if !strings.Contains(errMsg, "/v3/invoices/999.json") {
		t.Errorf("expected error to contain endpoint, got: %s", errMsg)
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	const rfc850GMT = "Monday, 02-Jan-06 15:04:05 GMT"
	tests := []struct {
		name      string
		val       string
		expected  time.Duration
		ok        bool
		overLimit bool
	}{
		{name: "empty string", val: ""},
		{name: "numeric seconds", val: "5", expected: 5 * time.Second, ok: true},
		{name: "leading zeros", val: "0005", expected: 5 * time.Second, ok: true},
		{name: "long leading zeros", val: strings.Repeat("0", 40) + "5", expected: 5 * time.Second, ok: true},
		{name: "zero", val: "0", ok: true},
		{name: "trimmed", val: " 5 ", expected: 5 * time.Second, ok: true},
		{name: "limit seconds", val: "60", expected: maxRetryAfterWait, ok: true},
		{name: "over limit seconds", val: "61", ok: true, overLimit: true},
		{name: "huge numeric", val: "999999999999999999999999999999", ok: true, overLimit: true},
		{name: "leading zeros over limit", val: strings.Repeat("0", 40) + "61", ok: true, overLimit: true},
		{name: "huge numeric with suffix", val: "999999999999999999999999abc"},
		{name: "invalid value", val: "abc"},
		{name: "negative value", val: "-1"},
		{name: "fractional value", val: "1.5"},
		{name: "plus sign", val: "+5"},
		{name: "future IMF-fixdate", val: now.Add(15 * time.Second).UTC().Format(http.TimeFormat), expected: 15 * time.Second, ok: true},
		{name: "past IMF-fixdate", val: now.Add(-time.Minute).UTC().Format(http.TimeFormat), ok: true},
		{name: "future RFC 850 GMT", val: now.Add(20 * time.Second).UTC().Format(rfc850GMT), expected: 20 * time.Second, ok: true},
		{name: "past RFC 850 GMT", val: now.Add(-time.Minute).UTC().Format(rfc850GMT), ok: true},
		{name: "RFC 850 UTC rejected", val: now.Add(20 * time.Second).UTC().Format(time.RFC850)},
		{name: "RFC 850 PST rejected", val: "Friday, 02-Jan-26 03:04:25 PST"},
		{name: "future asctime", val: now.Add(25 * time.Second).UTC().Format(time.ANSIC), expected: 25 * time.Second, ok: true},
		{name: "past asctime", val: now.Add(-time.Minute).UTC().Format(time.ANSIC), ok: true},
		{name: "invalid HTTP date", val: "Wed, 21 Oct 2015 07:28:00 XYZ"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseRetryAfterHeader(tt.val, now)
			if ok != tt.ok {
				t.Fatalf("ok=%v, want %v", ok, tt.ok)
			}
			if !ok {
				return
			}
			if tt.overLimit {
				if got <= maxRetryAfterWait {
					t.Fatalf("expected over-limit duration, got %v", got)
				}
				return
			}
			if got != tt.expected {
				t.Errorf("expected %v, got %v", tt.expected, got)
			}
		})
	}
}

func TestParseRetryAfterRFC850YearWindow(t *testing.T) {
	const rfc850GMT = "Monday, 02-Jan-06 15:04:05 GMT"
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	limit := now.AddDate(50, 0, 0)
	laterClock := time.Date(2050, time.June, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name      string
		now       time.Time
		val       string
		expected  time.Duration
		ok        bool
		overLimit bool
	}{
		{
			name:      "2026 year 69 expands to 2069",
			now:       now,
			val:       time.Date(2069, time.January, 2, 3, 4, 5, 0, time.UTC).Format(rfc850GMT),
			ok:        true,
			overLimit: true,
		},
		{
			name:      "exact 50 year boundary accepted",
			now:       now,
			val:       limit.Format(rfc850GMT),
			ok:        true,
			overLimit: true,
		},
		{
			name:     "just beyond 50 year boundary falls back to past",
			now:      now,
			val:      limit.Add(time.Second).Format(rfc850GMT),
			expected: 0,
			ok:       true,
		},
		{
			name: "Feb 29 in non leap expanded year rejected",
			now:  laterClock,
			val:  "Tuesday, 29-Feb-00 00:00:00 GMT",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseRetryAfterHeader(tt.val, tt.now)
			if ok != tt.ok {
				t.Fatalf("ok=%v, want %v", ok, tt.ok)
			}
			if !ok {
				return
			}
			if tt.overLimit {
				if got <= maxRetryAfterWait {
					t.Fatalf("expected over-limit duration, got %v", got)
				}
				return
			}
			if got != tt.expected {
				t.Errorf("expected %v, got %v", tt.expected, got)
			}
		})
	}
}
