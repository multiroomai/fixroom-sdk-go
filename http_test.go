//go:build go1.23

// ServeMux patterns ("GET /orders/{id}") and http.Request.Pattern need Go
// 1.23, and this module's go 1.21 line would otherwise keep the old mux.
//go:debug httpmuxgo121=0

package fixroom

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newMux(c *Client) *http.ServeMux {
	mux := http.NewServeMux()
	logger := slog.New(c.SlogHandler(nil))
	mux.HandleFunc("GET /orders/{id}", func(w http.ResponseWriter, r *http.Request) {
		FromContext(r.Context()).Info("loading order", "order.id", r.PathValue("id"))
		logger.InfoContext(r.Context(), "through slog")
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/missing", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	mux.HandleFunc("/panic", func(http.ResponseWriter, *http.Request) { panic(errors.New("nil map")) })
	mux.HandleFunc("/flush", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := w.(http.Flusher); !ok {
			http.Error(w, "no flusher", 500)
			return
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			http.Error(w, err.Error(), 500)
		}
	})
	mux.HandleFunc("/health", func(http.ResponseWriter, *http.Request) {})
	return mux
}

func TestMiddlewareLogsRequests(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{})
	h := c.Middleware(newMux(c), WithIgnore(func(r *http.Request) bool { return r.URL.Path == "/health" }))

	req := httptest.NewRequest("GET", "/orders/42?token=secret", nil)
	req.Header.Set("X-Request-ID", "req-1")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Header().Get("X-Request-ID") != "req-1" {
		t.Errorf("response request id %q", w.Header().Get("X-Request-ID"))
	}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/missing", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/health", nil))
	flush(t, c)

	got := f.records()
	if len(got) != 4 {
		t.Fatalf("records %v", got)
	}
	inside, viaSlog, request, missing := got[0], got[1], got[2], got[3]
	for _, rec := range []map[string]any{inside, viaSlog, request} {
		a := attrs(rec)
		if a["request.id"] != "req-1" || a["http.request.method"] != "GET" || a["url.path"] != "/orders/42" {
			t.Errorf("request attributes missing from %v", rec)
		}
	}
	if attrs(inside)["order.id"] != "42" {
		t.Errorf("inside %v", inside)
	}
	if request["message"] != "GET /orders/{id} 200" || request["event"] != "http.request" || request["level"] != "info" {
		t.Errorf("request record %v", request)
	}
	a := attrs(request)
	if a["http.route"] != "/orders/{id}" || num(a["http.response.status_code"]) != 200 || num(a["http.server.request.duration_ms"]) < 0 {
		t.Errorf("request attributes %v", a)
	}
	for _, rec := range got {
		if strings.Contains(attrs(rec)["url.path"].(string), "token") {
			t.Errorf("the query string was recorded: %v", rec)
		}
	}
	if missing["level"] != "warn" || num(attrs(missing)["http.response.status_code"]) != 404 {
		t.Errorf("404 record %v", missing)
	}
	if id, _ := attrs(missing)["request.id"].(string); len(id) != 36 {
		t.Errorf("generated request id %q", id)
	}
}

func TestMiddlewareRecoversPanics(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{})
	h := c.Middleware(newMux(c))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/panic", nil))
	if w.Code != 500 {
		t.Errorf("answered %d", w.Code)
	}
	flush(t, c)
	got := f.records()
	if len(got) != 2 {
		t.Fatalf("records %v", got)
	}
	report, request := got[0], got[1]
	exc := exception(report)
	if report["level"] != "error" || report["event"] != "exception" || exc["type"] != "*errors.errorString" || exc["message"] != "nil map" {
		t.Errorf("report %v", report)
	}
	if !strings.Contains(exc["stacktrace"].(string), "panic(") {
		t.Errorf("stack %s", exc["stacktrace"])
	}
	a := attrs(report)
	if a["url.path"] != "/panic" || a["http.request.method"] != "POST" || a["error.source"] != "net/http" || num(a["http.response.status_code"]) != 500 {
		t.Errorf("report attributes %v", a)
	}
	if request["level"] != "error" || request["message"] != "POST /panic 500" {
		t.Errorf("request record %v", request)
	}
}

func TestMiddlewareRepanicsWhenAsked(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{})
	h := c.Middleware(newMux(c), WithRepanic(), WithoutRequestLogs())
	func() {
		defer func() {
			if recover() == nil {
				t.Error("no panic came through")
			}
		}()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/panic", nil))
	}()
	flush(t, c)
	if got := f.records(); len(got) != 1 || got[0]["event"] != "exception" {
		t.Errorf("records %v", got)
	}
}

func TestMiddlewareLetsAbortHandlerThrough(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{})
	h := c.Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	func() {
		defer func() {
			if recover() != http.ErrAbortHandler {
				t.Error("ErrAbortHandler was swallowed")
			}
		}()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	}()
	flush(t, c)
	if got := f.records(); len(got) != 0 {
		t.Errorf("records %v", got)
	}
}

func TestMiddlewareKeepsFlusher(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{})
	w := httptest.NewRecorder()
	c.Middleware(newMux(c)).ServeHTTP(w, httptest.NewRequest("GET", "/flush", nil))
	if w.Code != 200 || !w.Flushed {
		t.Errorf("answered %d (%s), flushed %v", w.Code, w.Body, w.Flushed)
	}
}

func TestMiddlewareWithRoute(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{})
	h := c.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusCreated) }),
		WithRoute(func(*http.Request) string { return "/users/:id" }))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("PUT", "/users/7", nil))
	flush(t, c)
	got := f.records()
	if len(got) != 1 || got[0]["message"] != "PUT /users/:id 201" {
		t.Errorf("records %v", got)
	}
}

func TestFromContextOutsideARequest(t *testing.T) {
	if FromContext(context.Background()) == nil || FromContext(nil) == nil {
		t.Fatal("FromContext returned nil")
	}
}

func TestRequestID(t *testing.T) {
	if requestID("abc-123:x.y_z") != "abc-123:x.y_z" {
		t.Error("a sensible id was replaced")
	}
	for _, bad := range []string{"", "has space", "<script>", strings.Repeat("a", 129)} {
		if got := requestID(bad); got == bad || len(got) != 36 {
			t.Errorf("requestID(%q) = %q", bad, got)
		}
	}
}
