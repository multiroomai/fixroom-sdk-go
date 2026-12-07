package fixroom

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestSlogHandler(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{})
	logger := slog.New(c.SlogHandler(&slog.HandlerOptions{AddSource: true})).
		With("service.part", "api").
		WithGroup("job").
		With("id", "j1")
	ctx := ContextWithTrace(context.Background(), "4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7")
	ctx = ContextWith(ctx, "tenant", "acme")

	logger.InfoContext(ctx, "started", "attempt", 2, slog.Group("db", "ms", 12))
	logger.ErrorContext(ctx, "failed", "err", errors.New("timeout"))
	flush(t, c)

	got := f.records()
	if len(got) != 2 {
		t.Fatalf("records %v", got)
	}
	info := got[0]
	if info["level"] != "info" || info["message"] != "started" {
		t.Errorf("record %v", info)
	}
	if info["traceId"] != "4bf92f3577b34da6a3ce929d0e0e4736" || info["spanId"] != "00f067aa0ba902b7" {
		t.Errorf("trace ids %v %v", info["traceId"], info["spanId"])
	}
	a := attrs(info)
	for k, v := range map[string]any{"service.part": "api", "job.id": "j1", "job.attempt": 2.0, "job.db.ms": 12.0, "tenant": "acme"} {
		if s, ok := v.(string); ok {
			if a[k] != s {
				t.Errorf("%s = %v, want %v", k, a[k], v)
			}
		} else if num(a[k]) != v {
			t.Errorf("%s = %v, want %v", k, a[k], v)
		}
	}
	if !strings.HasSuffix(a["code.filepath"].(string), "slog_test.go") || num(a["code.lineno"]) <= 0 ||
		!strings.HasSuffix(a["code.function"].(string), "TestSlogHandler") {
		t.Errorf("source %v %v %v", a["code.filepath"], a["code.lineno"], a["code.function"])
	}
	failed := got[1]
	exc := exception(failed)
	if failed["level"] != "error" || exc["type"] != "*errors.errorString" || exc["message"] != "timeout" {
		t.Errorf("record %v", failed)
	}
	if strings.Contains(exc["stacktrace"].(string), "log/slog.") {
		t.Errorf("stack keeps slog's frames: %s", exc["stacktrace"])
	}
}

func TestSlogLevels(t *testing.T) {
	cases := map[slog.Level]Level{
		SlogLevelTrace:      LevelTrace,
		slog.LevelDebug:     LevelDebug,
		slog.LevelInfo:      LevelInfo,
		slog.LevelWarn:      LevelWarn,
		slog.LevelError:     LevelError,
		slog.LevelError + 1: LevelFatal,
		SlogLevelFatal:      LevelFatal,
	}
	for in, want := range cases {
		if got := levelFromSlog(in); got != want {
			t.Errorf("%v → %v, want %v", in, got, want)
		}
	}
}

func TestSlogHandlerFilters(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{MinLevel: LevelInfo})
	h := c.SlogHandler(&slog.HandlerOptions{
		Level: slog.LevelInfo,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == "password" {
				return slog.Attr{}
			}
			return a
		},
	})
	if h.Enabled(context.Background(), slog.LevelDebug) {
		t.Error("debug is enabled")
	}
	logger := slog.New(h)
	logger.Debug("no")
	logger.Info("yes", "password", "hunter2", "user", "ana")
	flush(t, c)
	got := f.records()
	if len(got) != 1 {
		t.Fatalf("records %v", got)
	}
	if _, has := attrs(got[0])["password"]; has || attrs(got[0])["user"] != "ana" {
		t.Errorf("attributes %v", attrs(got[0]))
	}
}

func TestTee(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{})
	var out bytes.Buffer
	logger := slog.New(Tee(slog.NewTextHandler(&out, nil), c.SlogHandler(nil))).With("k", "v")
	logger.Warn("both")
	flush(t, c)
	if !strings.Contains(out.String(), "msg=both k=v") {
		t.Errorf("text handler got %q", out.String())
	}
	if got := f.records(); len(got) != 1 || attrs(got[0])["k"] != "v" {
		t.Errorf("records %v", got)
	}
}

// The SDK's warnings must not go through slog's default, which an app may
// have pointed at the SDK's own handler.
func TestNoLoopThroughSlogDefault(t *testing.T) {
	f := newFake(t)
	warnings := captureWarnings(t)
	f.setRespond(func(string, int) (int, http.Header, string) { return 400, nil, `{"error":"bad"}` })
	c := newTestClient(t, f, Options{})
	previous := slog.Default()
	slog.SetDefault(slog.New(c.SlogHandler(nil)))
	defer slog.SetDefault(previous)
	slog.Info("one")
	done := make(chan struct{})
	go func() { _ = c.Flush(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Flush hung")
	}
	if !strings.Contains(warnings(), "Fixroom refused") {
		t.Errorf("warnings %q", warnings())
	}
	if s := c.Stats(); s.Queued != 0 {
		t.Errorf("the warning was fed back into the queue: %+v", s)
	}
}
