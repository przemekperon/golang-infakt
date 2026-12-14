package infakt

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type regressionTransport func(*http.Request) (*http.Response, error)

func (f regressionTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func regressionResponse(req *http.Request, status int, body io.ReadCloser) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: body, Request: req}
}

func TestWritesAreNeverRetried(t *testing.T) {
	for _, status := range []int{500, 503, 429} {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
			t.Run(method+http.StatusText(status), func(t *testing.T) {
				calls := 0
				c := newTestClient("fake-key", WithHTTPClient(&http.Client{Transport: regressionTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					return regressionResponse(r, status, io.NopCloser(strings.NewReader(`{"error":"ambiguous","errors":{"test":["detail"]}}`))), nil
				})}))
				defer c.Close()
				req, _ := c.newRequest(context.Background(), method, "/test", map[string]string{"test": "value"})
				err := c.do(req, nil)
				var apiErr *ErrorResponse
				if !errors.As(err, &apiErr) || apiErr.StatusCode != status || apiErr.Message != "ambiguous" || len(apiErr.Errors["test"]) != 1 {
					t.Fatalf("expected original API error: %v", err)
				}
				if status == 429 || status == 503 {
					if !errors.Is(err, ErrRateLimited) {
						t.Fatalf("sentinel lost: %v", err)
					}
				}
				if calls != 1 {
					t.Fatalf("write attempted %d times", calls)
				}
			})
		}
	}
}

func TestInvoiceSideEffectsAttemptedOnce(t *testing.T) {
	for _, action := range []string{"create", "email", "pdf"} {
		t.Run(action, func(t *testing.T) {
			var saved int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost && action != "pdf" {
					t.Errorf("unexpected method %s", r.Method)
				}
				atomic.AddInt32(&saved, 1) // The operation takes effect before the server fails.
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"response lost after saving"}`))
			}))
			defer server.Close()
			c := newTestClient("fake-key", WithBaseURL(server.URL))
			defer c.Close()
			var err error
			switch action {
			case "create":
				_, err = c.Invoices.Create(context.Background(), &Invoice{})
			case "pdf":
				_, err = c.Invoices.GetPDF(context.Background(), "test", "", "")
			default:
				err = c.Invoices.SendByEmail(context.Background(), "test", nil)
			}
			if err == nil || atomic.LoadInt32(&saved) != 1 {
				t.Fatalf("err=%v, side effects=%d", err, saved)
			}
		})
	}
}

func TestReadRetryBounds(t *testing.T) {
	for _, status := range []int{500, 429} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			calls := 0
			c := newTestClient("fake-key", WithHTTPClient(&http.Client{Transport: regressionTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				resp := regressionResponse(r, status, io.NopCloser(strings.NewReader(`{"error":"still failing"}`)))
				resp.Header.Set("Retry-After", "0")
				return resp, nil
			})}))
			defer c.Close()
			req, _ := c.newRequest(context.Background(), http.MethodHead, "/test", nil)
			err := c.do(req, nil)
			expected := 3
			if status == 429 {
				expected = 2
			}
			if err == nil || calls != expected {
				t.Fatalf("err=%v attempts=%d want %d", err, calls, expected)
			}
		})
	}
}

type regressionBody struct {
	io.Reader
	closed bool
}

func (b *regressionBody) Close() error { b.closed = true; return nil }

func TestRetryReplaysBody(t *testing.T) {
	var payloads []string
	var bodies []*regressionBody
	c := newTestClient("fake-key", WithHTTPClient(&http.Client{Transport: regressionTransport(func(r *http.Request) (*http.Response, error) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		payloads = append(payloads, string(data))
		if r.ContentLength != int64(len(data)) || r.Header.Get("Custom") != "kept" {
			t.Error("request metadata lost")
		}
		status := http.StatusOK
		if len(payloads) == 1 {
			status = http.StatusTooManyRequests
		}
		body := &regressionBody{Reader: strings.NewReader(`{}`)}
		bodies = append(bodies, body)
		resp := regressionResponse(r, status, body)
		resp.Header.Set("Retry-After", "0")
		return resp, nil
	})}))
	defer c.Close()
	req, _ := c.newRequest(context.Background(), http.MethodGet, "/test", map[string]string{"note": "exact"})
	req.Header.Set("Custom", "kept")
	if err := c.do(req, nil); err != nil {
		t.Fatal(err)
	}
	if len(payloads) != 2 || payloads[0] != payloads[1] || payloads[0] == "" {
		t.Fatalf("payloads: %q", payloads)
	}
	for _, body := range bodies {
		if !body.closed {
			t.Error("response body left open")
		}
	}
}

func TestRetryBodyUnavailable(t *testing.T) {
	for _, mode := range []string{"missing", "error"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			body := &regressionBody{Reader: strings.NewReader(`{}`)}
			replayErr := errors.New("cannot recreate body")
			c := newTestClient("fake-key", WithHTTPClient(&http.Client{Transport: regressionTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				_, _ = io.Copy(io.Discard, r.Body)
				_ = r.Body.Close()
				resp := regressionResponse(r, http.StatusTooManyRequests, body)
				resp.Header.Set("Retry-After", "0")
				return resp, nil
			})}))
			defer c.Close()
			req, _ := c.newRequest(context.Background(), http.MethodGet, "/test", map[string]string{"x": "y"})
			if mode == "missing" {
				req.GetBody = nil
			} else {
				req.GetBody = func() (io.ReadCloser, error) { return nil, replayErr }
			}
			err := c.do(req, nil)
			if mode == "missing" && !errors.Is(err, ErrRateLimited) {
				t.Fatalf("original API error lost: %v", err)
			}
			if mode == "error" && !errors.Is(err, replayErr) {
				t.Fatalf("replay error lost: %v", err)
			}
			if calls != 1 || !body.closed {
				t.Fatalf("calls=%d closed=%v", calls, body.closed)
			}
		})
	}
}

func TestCancellationDuringBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	received := make(chan struct{})
	var calls int32
	c := newTestClient("fake-key", WithHTTPClient(&http.Client{Transport: regressionTransport(func(r *http.Request) (*http.Response, error) {
		atomic.AddInt32(&calls, 1)
		close(received)
		resp := regressionResponse(r, 429, io.NopCloser(strings.NewReader(`{}`)))
		resp.Header.Set("Retry-After", "60")
		return resp, nil
	})}))
	defer c.Close()
	req, _ := c.newRequest(ctx, http.MethodGet, "/test", nil)
	done := make(chan error, 1)
	go func() { done <- c.do(req, nil) }()
	<-received
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("backoff ignored cancellation")
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("attempts=%d", calls)
	}
}

func TestCancellationBeforeAndDuringLimiter(t *testing.T) {
	for _, raw := range []bool{false, true} {
		for _, limited := range []bool{false, true} {
			for _, preCancelled := range []bool{false, true} {
				t.Run(strings.Join([]string{map[bool]string{true: "raw", false: "json"}[raw], map[bool]string{true: "limited", false: "unlimited"}[limited], map[bool]string{true: "before", false: "during"}[preCancelled]}, "/"), func(t *testing.T) {
					// Unlimited calls are tested only with cancellation before dispatch.
					if !limited && !preCancelled {
						return
					}
					var calls int32
					interval := time.Duration(0)
					if limited {
						interval = time.Hour
					}
					c := newTestClient("fake-key", WithRateLimit(interval), WithHTTPClient(&http.Client{Transport: regressionTransport(func(r *http.Request) (*http.Response, error) {
						atomic.AddInt32(&calls, 1)
						return regressionResponse(r, 200, io.NopCloser(strings.NewReader(`{}`))), nil
					})}))
					defer c.Close()
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					if preCancelled {
						cancel()
					}
					req, _ := c.newRequest(ctx, http.MethodGet, "/test", nil)
					started := make(chan struct{})
					done := make(chan error, 1)
					go func() {
						close(started)
						var err error
						if raw {
							_, err = c.doRaw(req)
						} else {
							err = c.do(req, nil)
						}
						done <- err
					}()
					<-started
					cancel()
					select {
					case err := <-done:
						if !errors.Is(err, context.Canceled) {
							t.Fatal(err)
						}
					case <-time.After(5 * time.Second):
						t.Fatal("limiter ignored cancellation")
					}
					if atomic.LoadInt32(&calls) != 0 {
						t.Fatalf("transport invoked after cancellation: %d", calls)
					}
				})
			}
		}
	}
}

func TestConcurrentCallsWithCancellation(t *testing.T) {
	var calls int32
	c := newTestClient("fake-key", WithRateLimit(time.Millisecond), WithHTTPClient(&http.Client{Transport: regressionTransport(func(r *http.Request) (*http.Response, error) {
		atomic.AddInt32(&calls, 1)
		return regressionResponse(r, 200, io.NopCloser(strings.NewReader(`{}`))), nil
	})}))
	defer c.Close()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if i%2 == 0 {
				cancel()
			}
			req, _ := c.newRequest(ctx, http.MethodGet, "/test", nil)
			err := c.do(req, nil)
			if i%2 == 0 && !errors.Is(err, context.Canceled) {
				t.Errorf("canceled call: %v", err)
			}
			if i%2 != 0 && err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if atomic.LoadInt32(&calls) != 10 {
		t.Fatalf("unexpected transport calls %d", calls)
	}
}

func TestRedirectSecurity(t *testing.T) {
	var destinationCalls int32
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&destinationCalls, 1)
		if r.Header.Get("X-inFakt-ApiKey") != "" {
			t.Error("key leaked")
		}
		w.WriteHeader(200)
	}))
	defer destination.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cross":
			http.Redirect(w, r, destination.URL, http.StatusFound)
		case "/same":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/ok":
			if r.Header.Get("X-inFakt-ApiKey") != "fake-key" {
				t.Error("same origin key lost")
			}
			w.WriteHeader(200)
		}
	}))
	defer server.Close()
	c := newTestClient("fake-key", WithBaseURL(server.URL))
	defer c.Close()
	for _, path := range []string{"/cross", "/same", "/loop"} {
		req, _ := c.newRequest(context.Background(), http.MethodGet, path, nil)
		err := c.do(req, nil)
		if (path == "/same") != (err == nil) {
			t.Fatalf("path=%s err=%v", path, err)
		}
	}
	if atomic.LoadInt32(&destinationCalls) != 0 {
		t.Fatal("cross-origin destination received request")
	}
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, destination.URL, http.StatusFound) }))
	defer tlsServer.Close()
	tlsClient := newTestClient("fake-key", WithBaseURL(tlsServer.URL), WithHTTPClient(tlsServer.Client()))
	defer tlsClient.Close()
	req, _ := tlsClient.newRequest(context.Background(), http.MethodGet, "/test", nil)
	if err := tlsClient.do(req, nil); err == nil {
		t.Fatal("HTTPS downgrade succeeded")
	}
	if atomic.LoadInt32(&destinationCalls) != 0 {
		t.Fatal("downgrade destination received request")
	}
}

func TestRedirectComposesUserPolicyWithoutMutatingClient(t *testing.T) {
	for _, lastResponse := range []bool{false, true} {
		t.Run(map[bool]string{true: "last response", false: "error"}[lastResponse], func(t *testing.T) {
			var callbacks int
			userErr := errors.New("user refused redirect")
			jar, _ := cookiejar.New(nil)
			custom := &http.Client{Timeout: 12 * time.Second, Jar: jar, Transport: http.DefaultTransport, CheckRedirect: func(*http.Request, []*http.Request) error {
				callbacks++
				if lastResponse {
					return http.ErrUseLastResponse
				}
				return userErr
			}}
			callbackPointer := reflect.ValueOf(custom.CheckRedirect).Pointer()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/same", http.StatusFound) }))
			defer server.Close()
			c := newTestClient("fake-key", WithBaseURL(server.URL), WithHTTPClient(custom))
			defer c.Close()
			if c.httpClient == custom || c.httpClient.Timeout != custom.Timeout || c.httpClient.Jar != jar || c.httpClient.Transport != custom.Transport {
				t.Fatal("client configuration not preserved")
			}
			req, _ := c.newRequest(context.Background(), http.MethodGet, "/test", nil)
			err := c.do(req, nil)
			if err == nil {
				t.Fatal("redirect refusal became success")
			}
			if !lastResponse && !errors.Is(err, userErr) {
				t.Fatalf("callback error lost: %v", err)
			}
			if callbacks != 1 || reflect.ValueOf(custom.CheckRedirect).Pointer() != callbackPointer {
				t.Fatal("caller policy changed")
			}
		})
	}
}

func TestSameOrigin(t *testing.T) {
	base, _ := url.Parse("https://EXAMPLE.test/path")
	for target, want := range map[string]bool{"https://example.test:443/other": true, "https://example.test:444/": false, "http://example.test/": false, "https://sub.example.test/": false, "https://other.test/": false} {
		u, _ := url.Parse(target)
		if got := sameOrigin(base, u); got != want {
			t.Errorf("%s got %v want %v", target, got, want)
		}
	}
}

func TestPDFIsNeverRetried(t *testing.T) {
	for _, status := range []int{500, 429} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			calls := 0
			c := newTestClient("fake-key", WithHTTPClient(&http.Client{Transport: regressionTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				return regressionResponse(r, status, io.NopCloser(strings.NewReader(`{"error":"ambiguous render"}`))), nil
			})}))
			defer c.Close()
			_, err := c.Invoices.GetPDF(context.Background(), "test", "", "")
			var apiErr *ErrorResponse
			if !errors.As(err, &apiErr) || apiErr.StatusCode != status || calls != 1 {
				t.Fatalf("err=%v calls=%d", err, calls)
			}
		})
	}
}

func TestRedirectSecurityPrecedesUserPolicy(t *testing.T) {
	var callbacks int
	var destinationCalls int32
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { atomic.AddInt32(&destinationCalls, 1) }))
	defer destination.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, destination.URL, http.StatusFound) }))
	defer source.Close()
	c := newTestClient("fake-key", WithBaseURL(source.URL), WithHTTPClient(&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { callbacks++; return http.ErrUseLastResponse }}))
	defer c.Close()
	req, _ := c.newRequest(context.Background(), http.MethodGet, "/test", nil)
	err := c.do(req, nil)
	if err == nil || callbacks != 0 || atomic.LoadInt32(&destinationCalls) != 0 {
		t.Fatalf("err=%v callbacks=%d requests=%d", err, callbacks, destinationCalls)
	}
	if strings.Contains(err.Error(), "fake-key") {
		t.Fatal("key appeared in error")
	}
}

func TestRedirectLoopBoundWithUserPolicy(t *testing.T) {
	var calls int32
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		http.Redirect(w, r, "/loop", http.StatusFound)
	}))
	defer source.Close()
	c := newTestClient("fake-key", WithBaseURL(source.URL), WithHTTPClient(&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}))
	defer c.Close()
	req, _ := c.newRequest(context.Background(), http.MethodGet, "/loop", nil)
	if err := c.do(req, nil); err == nil {
		t.Fatal("loop succeeded")
	}
	if atomic.LoadInt32(&calls) != 10 {
		t.Fatalf("loop requests %d", calls)
	}
}

func TestWriteNetworkFailureIsNotRetried(t *testing.T) {
	calls := 0
	networkErr := errors.New("connection lost after saving")
	c := newTestClient("fake-key", WithHTTPClient(&http.Client{Transport: regressionTransport(func(*http.Request) (*http.Response, error) { calls++; return nil, networkErr })}))
	defer c.Close()
	req, _ := c.newRequest(context.Background(), http.MethodPost, "/test", nil)
	if err := c.do(req, nil); !errors.Is(err, networkErr) {
		t.Fatalf("network error lost: %v", err)
	}
	if calls != 1 {
		t.Fatalf("write retried %d times", calls)
	}
}

func TestRedirectCallbackCannotChangeOrigin(t *testing.T) {
	var calls int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if r.Header.Get("X-inFakt-ApiKey") != "" {
			t.Error("key leaked via redirect callback URL mutation")
		}
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/ok", http.StatusFound)
	}))
	defer source.Close()
	c := newTestClient("fake-key", WithBaseURL(source.URL), WithHTTPClient(&http.Client{
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			r.URL, _ = url.Parse(target.URL)
			// The callback must not be able to change the reference origin either.
			via[0].URL, _ = url.Parse(target.URL)
			return nil
		},
	}))
	defer c.Close()
	req, _ := c.newRequest(context.Background(), http.MethodGet, "/test", nil)
	if err := c.do(req, nil); err == nil {
		t.Fatal("callback redirected request outside original origin")
	}
	if atomic.LoadInt32(&calls) != 0 {
		t.Fatalf("sent %d requests to foreign origin", calls)
	}
}

func TestCancellationDuringBodyReplay(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	replayedBody := &regressionBody{Reader: strings.NewReader(`{"x":"y"}`)}
	c := newTestClient("fake-key", WithHTTPClient(&http.Client{Transport: regressionTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Context().Err() != nil {
			t.Error("transport invoked after GetBody canceled context")
		}
		if r.Body != nil {
			_, _ = io.Copy(io.Discard, r.Body)
			_ = r.Body.Close()
		}
		resp := regressionResponse(r, http.StatusTooManyRequests, io.NopCloser(strings.NewReader(`{}`)))
		resp.Header.Set("Retry-After", "0")
		return resp, nil
	})}))
	defer c.Close()
	req, _ := c.newRequest(ctx, http.MethodGet, "/test", map[string]string{"x": "y"})
	req.GetBody = func() (io.ReadCloser, error) {
		cancel()
		return replayedBody, nil
	}
	if err := c.do(req, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled context, got %v", err)
	}
	if calls != 1 || !replayedBody.closed {
		t.Fatalf("requests=%d replayed body closed=%v", calls, replayedBody.closed)
	}
}

func TestRedirectHistoryMutationCannotChangeOrigin(t *testing.T) {
	var targetCalls int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&targetCalls, 1)
		if r.Header.Get("X-inFakt-ApiKey") != "" {
			t.Error("key leaked after redirect history mutation")
		}
	}))
	defer target.Close()
	var sourceCalls int32
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&sourceCalls, 1)
		if r.URL.Path == "/first" {
			http.Redirect(w, r, "/second", http.StatusFound)
			return
		}
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer source.Close()
	callbacks := 0
	c := newTestClient("fake-key", WithBaseURL(source.URL), WithHTTPClient(&http.Client{
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			callbacks++
			// Leave the current destination unchanged while corrupting the
			// origin that a subsequent CheckRedirect receives in its history.
			via[0].URL, _ = url.Parse(target.URL)
			return nil
		},
	}))
	defer c.Close()
	req, _ := c.newRequest(context.Background(), http.MethodGet, "/first", nil)
	if err := c.do(req, nil); err == nil {
		t.Fatal("redirect chain escaped the original origin")
	}
	if atomic.LoadInt32(&sourceCalls) != 2 || atomic.LoadInt32(&targetCalls) != 0 || callbacks != 1 {
		t.Fatalf("source requests=%d target requests=%d callbacks=%d", sourceCalls, targetCalls, callbacks)
	}
}

func TestBaseURLValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"relative", "api.example.com"},
		{"scheme relative", "//api.example.com"},
		{"unsupported scheme", "ftp://api.example.com"},
		{"non-http opaque", "mailto:user@example.com"},
		{"missing host http", "http://"},
		{"missing host https path", "https:///v3"},
		{"missing hostname port", "http://:8080"},
		{"spaces", "http://exa mple.com"},
		{"malformed", "http://[::1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int32
			c := newTestClient("fake-key", WithBaseURL(tc.raw), WithHTTPClient(&http.Client{Transport: regressionTransport(func(r *http.Request) (*http.Response, error) {
				atomic.AddInt32(&calls, 1)
				return regressionResponse(r, http.StatusOK, io.NopCloser(strings.NewReader(`{}`))), nil
			})}))
			defer c.Close()

			if _, err := c.newRequest(context.Background(), http.MethodGet, "/v3/vat_rates.json", nil); err == nil {
				t.Fatalf("newRequest accepted invalid base URL %q", tc.raw)
			}
			// Even a prebuilt request must not reach the transport with an
			// invalid client base URL configured.
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.invalid/test", nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.do(req, nil); err == nil {
				t.Fatalf("do accepted invalid base URL %q", tc.raw)
			}
			if atomic.LoadInt32(&calls) != 0 {
				t.Fatalf("transport called %d times", calls)
			}
		})
	}
}

func TestBaseURLErrorDoesNotLeakCredentials(t *testing.T) {
	const fakeURL = "http://fake-user:fake-password@example.invalid"
	for _, tc := range []struct {
		name   string
		raw    string
		reason string
	}{
		{name: "parse error", raw: fakeURL + "/%zz", reason: "invalid base URL"},
		{name: "malformed userinfo escape", raw: "http://fake-user%zz:fake-password@example.invalid/v3", reason: "invalid base URL"},
		{name: "missing host", raw: "http://fake-user:fake-password@/v3", reason: "host is required"},
		{name: "wrong scheme", raw: "ftp://fake-user:fake-password@example.invalid", reason: "scheme must be http or https"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int32
			c := newTestClient("fake-key", WithBaseURL(tc.raw), WithHTTPClient(&http.Client{Transport: regressionTransport(func(r *http.Request) (*http.Response, error) {
				atomic.AddInt32(&calls, 1)
				return regressionResponse(r, http.StatusOK, io.NopCloser(strings.NewReader(`{}`))), nil
			})}))
			defer c.Close()
			_, err := c.newRequest(context.Background(), http.MethodGet, "/v3/test.json", nil)
			if err == nil {
				t.Fatal("expected configuration error")
			}
			for _, leaked := range []string{
				tc.raw,
				fakeURL,
				"fake-user",
				"fake-password",
				"example.invalid",
				"%zz",
				"invalid URL escape",
			} {
				if strings.Contains(err.Error(), leaked) {
					t.Fatalf("error leaked %q: %v", leaked, err)
				}
			}
			var urlErr *url.Error
			if errors.As(err, &urlErr) {
				t.Fatalf("error exposes *url.Error with URL: %v", err)
			}
			if !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("error missing reason %q: %v", tc.reason, err)
			}
			req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.invalid/test", nil)
			if reqErr != nil {
				t.Fatal(reqErr)
			}
			if err := c.do(req, nil); err == nil {
				t.Fatal("do accepted invalid base URL")
			}
			if atomic.LoadInt32(&calls) != 0 {
				t.Fatalf("transport called %d times", calls)
			}
		})
	}
}

func TestBaseURLOptionOrder(t *testing.T) {
	c := newTestClient("fake-key", WithBaseURL("://bad"), WithBaseURL("http://127.0.0.1:4321"))
	defer c.Close()
	req, err := c.newRequest(context.Background(), http.MethodGet, "/v3/test.json", nil)
	if err != nil {
		t.Fatalf("later valid URL did not override error: %v", err)
	}
	if req.URL.Scheme != "http" || req.URL.Host != "127.0.0.1:4321" || req.URL.Path != "/v3/test.json" {
		t.Fatalf("unexpected URL %s", req.URL)
	}

	invalidLast := newTestClient("fake-key", WithBaseURL("http://127.0.0.1:4321"), WithBaseURL("ftp://example.com"))
	defer invalidLast.Close()
	if _, err := invalidLast.newRequest(context.Background(), http.MethodGet, "/v3/test.json", nil); err == nil {
		t.Fatal("later invalid URL did not override earlier valid URL")
	}

	validAgain := newTestClient("fake-key", WithBaseURL("://bad"), WithBaseURL("ftp://example.com"), WithBaseURL("http://127.0.0.1:4321"))
	defer validAgain.Close()
	if _, err := validAgain.newRequest(context.Background(), http.MethodGet, "/v3/test.json", nil); err != nil {
		t.Fatalf("final valid URL did not clear error: %v", err)
	}
}

func TestRetryAfterHonoredForRetryableReads(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		header func() string
	}{
		{name: "429 seconds zero", status: http.StatusTooManyRequests, header: func() string { return "0" }},
		{name: "429 past date", status: http.StatusTooManyRequests, header: func() string {
			return time.Now().Add(-time.Minute).UTC().Format(http.TimeFormat)
		}},
		{name: "503 seconds zero", status: http.StatusServiceUnavailable, header: func() string { return "0" }},
		{name: "503 past date", status: http.StatusServiceUnavailable, header: func() string {
			return time.Now().Add(-time.Minute).UTC().Format(http.TimeFormat)
		}},
		{name: "500 past date", status: http.StatusInternalServerError, header: func() string {
			return time.Now().Add(-time.Minute).UTC().Format(http.TimeFormat)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			c := newTestClient("fake-key", WithHTTPClient(&http.Client{Transport: regressionTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					resp := regressionResponse(r, tc.status, io.NopCloser(strings.NewReader(`{"error":"retry me"}`)))
					resp.Header.Set("Retry-After", tc.header())
					return resp, nil
				}
				return regressionResponse(r, http.StatusOK, io.NopCloser(strings.NewReader(`{"ok":true}`))), nil
			})}))
			defer c.Close()
			req, _ := c.newRequest(context.Background(), http.MethodGet, "/test", nil)
			if err := c.do(req, nil); err != nil {
				t.Fatalf("retry failed: %v", err)
			}
			if calls != 2 {
				t.Fatalf("calls=%d want 2", calls)
			}
		})
	}
}

func TestRetryAfterBeyondLimitReturnsOriginalResponse(t *testing.T) {
	longSeconds := "61"
	longDate := time.Now().Add(2 * time.Minute).UTC().Format(http.TimeFormat)
	for _, tc := range []struct {
		name   string
		status int
		header string
	}{
		{name: "503 seconds", status: http.StatusServiceUnavailable, header: longSeconds},
		{name: "503 date", status: http.StatusServiceUnavailable, header: longDate},
		{name: "429 seconds", status: http.StatusTooManyRequests, header: longSeconds},
		{name: "429 date", status: http.StatusTooManyRequests, header: longDate},
		{name: "500 seconds", status: http.StatusInternalServerError, header: longSeconds},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			c := newTestClient("fake-key", WithHTTPClient(&http.Client{Transport: regressionTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				resp := regressionResponse(r, tc.status, io.NopCloser(strings.NewReader(`{"error":"original"}`)))
				resp.Header.Set("Retry-After", tc.header)
				return resp, nil
			})}))
			defer c.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			req, _ := c.newRequest(ctx, http.MethodGet, "/test", nil)
			err := c.do(req, nil)
			var apiErr *ErrorResponse
			if !errors.As(err, &apiErr) || apiErr.StatusCode != tc.status || apiErr.Message != "original" {
				t.Fatalf("expected original API response, got %v", err)
			}
			if calls != 1 {
				t.Fatalf("calls=%d want 1", calls)
			}
		})
	}
}

func TestRetryAfterNeverRetriesWritesOrPDF(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		for _, kind := range []string{"write", "pdf"} {
			t.Run(strings.Join([]string{http.StatusText(status), kind}, "/"), func(t *testing.T) {
				var calls int32
				c := newTestClient("fake-key", WithHTTPClient(&http.Client{Transport: regressionTransport(func(r *http.Request) (*http.Response, error) {
					atomic.AddInt32(&calls, 1)
					resp := regressionResponse(r, status, io.NopCloser(strings.NewReader(`{"error":"ambiguous"}`)))
					resp.Header.Set("Retry-After", "0")
					return resp, nil
				})}))
				defer c.Close()
				var err error
				if kind == "pdf" {
					_, err = c.Invoices.GetPDF(context.Background(), "test", "", "")
				} else {
					req, _ := c.newRequest(context.Background(), http.MethodPost, "/v3/clients.json", map[string]string{"name": "x"})
					err = c.do(req, nil)
				}
				var apiErr *ErrorResponse
				if !errors.As(err, &apiErr) || apiErr.StatusCode != status {
					t.Fatalf("expected original API error, got %v", err)
				}
				if atomic.LoadInt32(&calls) != 1 {
					t.Fatalf("calls=%d want 1", calls)
				}
			})
		}
	}
}

func TestMalformedQueryEncodingRejectedBeforeSend(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rawQuery string
	}{
		{name: "bad escape", rawQuery: "token=fake-secret%zz"},
		{name: "truncated escape", rawQuery: "token=fake-secret%2"},
		{name: "trailing percent", rawQuery: "token=fake-secret%"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int32
			c := newTestClient("fake-key",
				WithBaseURL("http://example.invalid"),
				WithHTTPClient(&http.Client{Transport: regressionTransport(func(r *http.Request) (*http.Response, error) {
					atomic.AddInt32(&calls, 1)
					return regressionResponse(r, http.StatusOK, io.NopCloser(strings.NewReader(`{}`))), nil
				})}),
			)
			defer c.Close()

			_, err := c.newRequest(context.Background(), http.MethodGet, "/v3/test.json?"+tc.rawQuery, nil)
			if !errors.Is(err, errInvalidQuery) {
				t.Fatalf("newRequest error = %v, want fixed query error", err)
			}
			for _, leaked := range []string{tc.rawQuery, "fake-secret", "%zz", "%2"} {
				if strings.Contains(err.Error(), leaked) {
					t.Fatalf("newRequest error leaked %q: %v", leaked, err)
				}
			}

			req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.invalid/v3/test.json", nil)
			if reqErr != nil {
				t.Fatal(reqErr)
			}
			req.URL.RawQuery = tc.rawQuery
			err = c.do(req, nil)
			if !errors.Is(err, errInvalidQuery) {
				t.Fatalf("do error = %v, want fixed query error", err)
			}
			if strings.Contains(err.Error(), "fake-secret") {
				t.Fatalf("do error leaked value: %v", err)
			}
			if atomic.LoadInt32(&calls) != 0 {
				t.Fatalf("transport called %d times", calls)
			}
		})
	}
}

func TestQueryValidationAcceptsSemicolon(t *testing.T) {
	var calls int32
	var gotQuery string
	c := newTestClient("fake-key",
		WithBaseURL("http://example.invalid"),
		WithHTTPClient(&http.Client{Transport: regressionTransport(func(r *http.Request) (*http.Response, error) {
			atomic.AddInt32(&calls, 1)
			gotQuery = r.URL.RawQuery
			return regressionResponse(r, http.StatusOK, io.NopCloser(strings.NewReader(`{}`))), nil
		})}),
	)
	defer c.Close()

	const rawQuery = "filter=active;sort=name"
	req, err := c.newRequest(context.Background(), http.MethodGet, "/v3/test.json?"+rawQuery, nil)
	if err != nil {
		t.Fatalf("semicolon query rejected: %v", err)
	}
	if err := c.do(req, nil); err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if atomic.LoadInt32(&calls) != 1 || gotQuery != rawQuery {
		t.Fatalf("calls=%d query=%q", calls, gotQuery)
	}
}

func TestRetryAfterDelayExceedsDefaultBackoff(t *testing.T) {
	var calls int32
	var first, second time.Time
	c := newTestClient("fake-key", WithHTTPClient(&http.Client{Transport: regressionTransport(func(r *http.Request) (*http.Response, error) {
		switch atomic.AddInt32(&calls, 1) {
		case 1:
			first = time.Now()
			resp := regressionResponse(r, http.StatusServiceUnavailable, io.NopCloser(strings.NewReader(`{"error":"retry later"}`)))
			resp.Header.Set("Retry-After", "1")
			return resp, nil
		default:
			second = time.Now()
			return regressionResponse(r, http.StatusOK, io.NopCloser(strings.NewReader(`{"ok":true}`))), nil
		}
	})}))
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := c.newRequest(ctx, http.MethodGet, "/test", nil)
	if err := c.do(req, nil); err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("calls=%d want 2", calls)
	}
	if elapsed := second.Sub(first); elapsed < time.Second {
		t.Fatalf("second attempt after %v, want at least 1s", elapsed)
	}
}

func TestRetryFallbackWithoutValidRetryAfter(t *testing.T) {
	nonGMT := time.Now().Add(time.Minute).UTC().Format(time.RFC850)
	for _, tc := range []struct {
		name   string
		header string
		set    bool
	}{
		{name: "missing header"},
		{name: "invalid header", header: "not-a-date", set: true},
		{name: "RFC 850 non-GMT header", header: nonGMT, set: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int32
			var first, second time.Time
			c := newTestClient("fake-key", WithHTTPClient(&http.Client{Transport: regressionTransport(func(r *http.Request) (*http.Response, error) {
				switch atomic.AddInt32(&calls, 1) {
				case 1:
					first = time.Now()
					resp := regressionResponse(r, http.StatusServiceUnavailable, io.NopCloser(strings.NewReader(`{"error":"retry later"}`)))
					if tc.set {
						resp.Header.Set("Retry-After", tc.header)
					}
					return resp, nil
				default:
					second = time.Now()
					return regressionResponse(r, http.StatusOK, io.NopCloser(strings.NewReader(`{"ok":true}`))), nil
				}
			})}))
			defer c.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req, _ := c.newRequest(ctx, http.MethodGet, "/test", nil)
			if err := c.do(req, nil); err != nil {
				t.Fatalf("request failed: %v", err)
			}
			if atomic.LoadInt32(&calls) != 2 {
				t.Fatalf("calls=%d want 2", calls)
			}
			if elapsed := second.Sub(first); elapsed < initialRetryWait {
				t.Fatalf("fallback attempt after %v, want at least %v", elapsed, initialRetryWait)
			}
		})
	}
}
