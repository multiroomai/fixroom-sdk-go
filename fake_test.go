package fixroom

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeFixroom is a stand-in Fixroom: it records what the SDK posts and
// answers as the test tells it to.
type fakeFixroom struct {
	*httptest.Server
	mu       sync.Mutex
	requests []fakeRequest
	// respond, when set, decides the answer to a request (by path and the
	// request's index among those to that path).
	respond func(path string, index int) (status int, header http.Header, body string)
}

type fakeRequest struct {
	Path   string
	Header http.Header
	Body   map[string]any
}

func newFake(t *testing.T) *fakeFixroom {
	t.Helper()
	f := &fakeFixroom{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		var body map[string]any
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		if err := decoder.Decode(&body); err != nil {
			t.Errorf("the SDK sent a body that is not JSON: %v: %s", err, data)
		}
		f.mu.Lock()
		index := 0
		for _, req := range f.requests {
			if req.Path == r.URL.Path {
				index++
			}
		}
		f.requests = append(f.requests, fakeRequest{r.URL.Path, r.Header.Clone(), body})
		respond := f.respond
		f.mu.Unlock()
		if respond != nil {
			status, header, text := respond(r.URL.Path, index)
			for k, v := range header {
				w.Header()[k] = v
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, text)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/feedback") {
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":"t_1"}`)
			return
		}
		logs, _ := body["logs"].([]any)
		_ = json.NewEncoder(w).Encode(map[string]any{"accepted": len(logs), "dropped": 0})
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeFixroom) setRespond(fn func(path string, index int) (int, http.Header, string)) {
	f.mu.Lock()
	f.respond = fn
	f.mu.Unlock()
}

func (f *fakeFixroom) all() []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRequest(nil), f.requests...)
}

// records are every log record received, in order.
func (f *fakeFixroom) records() []map[string]any {
	var out []map[string]any
	for _, req := range f.all() {
		logs, _ := req.Body["logs"].([]any)
		for _, entry := range logs {
			out = append(out, entry.(map[string]any))
		}
	}
	return out
}

// waitRecords waits until at least n records arrived.
func (f *fakeFixroom) waitRecords(t *testing.T, n int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := f.records()
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("waited for %d records, got %d: %v", n, len(got), got)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// newTestClient makes a client against the fake that only sends on Flush,
// unless the test's options say otherwise.
func newTestClient(t *testing.T, f *fakeFixroom, opts Options) *Client {
	t.Helper()
	opts.Key = "fxk_test"
	opts.Host = f.URL
	if opts.FlushInterval == 0 {
		opts.FlushInterval = time.Hour
	}
	c := New(opts)
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

func flush(t *testing.T, c *Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
}

// captureWarnings collects what the SDK prints to stderr during the test.
func captureWarnings(t *testing.T) func() string {
	t.Helper()
	var buf bytes.Buffer
	var mu sync.Mutex
	warnMu.Lock()
	previous := warnOutput
	warnOutput = writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	})
	warnMu.Unlock()
	t.Cleanup(func() {
		warnMu.Lock()
		warnOutput = previous
		warnMu.Unlock()
	})
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
}

type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(p []byte) (int, error) { return w(p) }

func attrs(rec map[string]any) map[string]any {
	a, _ := rec["attributes"].(map[string]any)
	return a
}

func exception(rec map[string]any) map[string]any {
	e, _ := rec["exception"].(map[string]any)
	return e
}

func num(v any) float64 {
	switch n := v.(type) {
	case json.Number:
		f, _ := n.Float64()
		return f
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	}
	return -1
}
