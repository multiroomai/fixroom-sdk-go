package fixroom

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"net"
	"net/http"
	"strings"
	"time"
)

// HTTPOption configures Middleware.
type HTTPOption func(*httpConfig)

type httpConfig struct {
	ignore        func(*http.Request) bool
	noRequestLogs bool
	repanic       bool
	route         func(*http.Request) string
}

// WithIgnore leaves the requests it returns true for out of request
// logging, e.g. health checks. Their panics are still reported.
func WithIgnore(ignore func(*http.Request) bool) HTTPOption {
	return func(c *httpConfig) { c.ignore = ignore }
}

// WithoutRequestLogs turns off the record per request; panics are still
// reported and request.id is still put in the context.
func WithoutRequestLogs() HTTPOption {
	return func(c *httpConfig) { c.noRequestLogs = true }
}

// WithRepanic panics again after a panic is reported and answered, for a
// server or outer middleware that should see it too. By default the
// middleware stops the panic there.
func WithRepanic() HTTPOption {
	return func(c *httpConfig) { c.repanic = true }
}

// WithRoute names the route a request matched, read after the handler has
// run, for routers other than http.ServeMux (whose pattern is read on its
// own, from Go 1.23). With chi:
//
//	fixroom.WithRoute(func(r *http.Request) string {
//		return chi.RouteContext(r.Context()).RoutePattern()
//	})
func WithRoute(route func(*http.Request) string) HTTPOption {
	return func(c *httpConfig) { c.route = route }
}

// Middleware wraps a handler for the default client (looked up per
// request). For each request it:
//
//   - takes a request id from X-Request-ID when the caller sent a sensible
//     one, or makes one, and answers with it in the same header;
//   - puts request.id, http.request.method and url.path in the request's
//     context, for FromContext and for slog calls given r.Context();
//   - logs one record when the handler returns (event "http.request",
//     message "GET /orders/{id} 200"): 5xx as error, 4xx as warn, the rest
//     as info, with the route, status and duration. Query strings are never
//     recorded;
//   - recovers a panic, reports it as an error with the request's
//     attributes and stack, and answers 500 if nothing was written yet
//     (http.ErrAbortHandler is let through untouched, as net/http expects).
//
// The ResponseWriter it hands on keeps http.Flusher and http.Hijacker, and
// unwraps for http.ResponseController.
//
// Wrap the whole router (http.ServeMux, chi, gorilla/mux, a gin or echo
// engine), so every request passes through it:
//
//	http.ListenAndServe(":8080", fixroom.Middleware(mux))
func Middleware(next http.Handler, opts ...HTTPOption) http.Handler {
	return newMiddleware(nil, next, opts)
}

// Middleware is the package-level Middleware for this client.
func (c *Client) Middleware(next http.Handler, opts ...HTTPOption) http.Handler {
	if c == nil {
		c = noopClient
	}
	return newMiddleware(c, next, opts)
}

// NewMiddleware returns Middleware in the func(http.Handler) http.Handler
// shape routers take: chi's r.Use, gorilla/mux's r.Use, and echo's
// e.Use(echo.WrapMiddleware(fixroom.NewMiddleware())).
func NewMiddleware(opts ...HTTPOption) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler { return newMiddleware(nil, next, opts) }
}

func newMiddleware(c *Client, next http.Handler, opts []HTTPOption) http.Handler {
	m := &middleware{client: c, next: next}
	for _, opt := range opts {
		if opt != nil {
			opt(&m.config)
		}
	}
	return m
}

type middleware struct {
	client *Client // nil: the default client
	next   http.Handler
	config httpConfig
}

const requestIDHeader = "X-Request-ID"

func (m *middleware) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c := m.client
	if c == nil {
		c = Default()
	}
	started := time.Now()
	id := requestID(r.Header.Get(requestIDHeader))
	w.Header().Set(requestIDHeader, id)
	path := "/"
	if r.URL != nil && r.URL.Path != "" {
		path = r.URL.Path
	}
	s := derive(r.Context())
	s.client = m.client
	s.attrs = merge(s.attrs, map[string]any{"request.id": id, "http.request.method": r.Method, "url.path": path})
	r = r.WithContext(context.WithValue(r.Context(), scopeKey{}, s))
	logger := &Logger{client: c, attrs: s.attrs, traceID: s.traceID, spanID: s.spanID}
	rw := &responseWriter{ResponseWriter: w}

	defer func() {
		recovered := recover()
		if recovered == http.ErrAbortHandler {
			panic(recovered)
		}
		route := m.routeOf(r)
		if recovered != nil {
			if !rw.wroteHeader && !rw.hijacked {
				rw.WriteHeader(http.StatusInternalServerError)
			}
			if c.captureErrors {
				raw := map[string]any{"http.response.status_code": http.StatusInternalServerError}
				if route != "" {
					raw["http.route"] = route
				}
				c.reportPanic(logger, LevelError, recovered, raw, "net/http")
			}
		}
		if !m.config.noRequestLogs && (m.config.ignore == nil || !m.config.ignore(r)) {
			m.logRequest(c, logger, r.Method, path, route, rw.statusCode(), time.Since(started))
		}
		if recovered != nil && m.config.repanic {
			panic(recovered)
		}
	}()
	m.next.ServeHTTP(rw, r)
}

func (m *middleware) routeOf(r *http.Request) string {
	if m.config.route != nil {
		if route := m.config.route(r); route != "" {
			return route
		}
	}
	pattern := requestPattern(r)
	// A ServeMux pattern is "[METHOD ][HOST]/[PATH]"; the method is logged
	// on its own.
	if i := strings.IndexByte(pattern, ' '); i >= 0 {
		pattern = strings.TrimSpace(pattern[i+1:])
	}
	return pattern
}

func (m *middleware) logRequest(c *Client, logger *Logger, method, path, route string, status int, elapsed time.Duration) {
	level := LevelInfo
	switch {
	case status >= 500:
		level = LevelError
	case status >= 400:
		level = LevelWarn
	}
	if !c.accepts(level) {
		return
	}
	shown := path
	raw := map[string]any{
		"http.response.status_code":       status,
		"http.server.request.duration_ms": math.Round(float64(elapsed)/float64(time.Millisecond)*10) / 10,
	}
	if route != "" {
		shown = route
		raw["http.route"] = route
	}
	logger.emit(c, level, fmt.Sprintf("%s %s %d", method, shown, status), "http.request", raw, nil)
}

// requestID keeps an incoming id when it is a sensible one (1 to 128 of
// letters, digits, "_", ".", ":" and "-"), so a caller's id can be matched
// to the logs, and otherwise makes a random one.
func requestID(incoming string) string {
	if len(incoming) >= 1 && len(incoming) <= 128 {
		ok := true
		for _, ch := range incoming {
			if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '_' || ch == '.' || ch == ':' || ch == '-') {
				ok = false
				break
			}
		}
		if ok {
			return incoming
		}
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	b[6] = b[6]&0x0f | 0x40 // a version 4 UUID
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// responseWriter records the status a handler answered with.
type responseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	hijacked    bool
}

func (w *responseWriter) WriteHeader(code int) {
	// 1xx informational answers (but 101) come before the real one.
	if !w.wroteHeader && (code < 100 || code >= 200 || code == http.StatusSwitchingProtocols) {
		w.status, w.wroteHeader = code, true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *responseWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.status, w.wroteHeader = http.StatusOK, true
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the server's own writer.
func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Flush implements http.Flusher for code that asserts it rather than
// using http.ResponseController. It does nothing when the server's writer
// cannot flush.
func (w *responseWriter) Flush() {
	if !w.wroteHeader {
		w.status, w.wroteHeader = http.StatusOK, true
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

// Hijack implements http.Hijacker, for websockets; it fails when the
// server's writer cannot hijack.
func (w *responseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, buf, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.hijacked = true
	}
	return conn, buf, err
}

func (w *responseWriter) statusCode() int {
	switch {
	case w.wroteHeader:
		return w.status
	case w.hijacked:
		return http.StatusSwitchingProtocols
	}
	// Nothing written: net/http answers 200 when the handler returns.
	return http.StatusOK
}
