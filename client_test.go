package fixroom

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSendsTheWireFormat(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{Service: "billing", Environment: "production", Release: "4f2c9e1", Resource: map[string]any{"region": "eu"}})
	c.Info("order placed", "order.id", "o_1", "amount", 42, map[string]any{"paid": true})
	flush(t, c)

	reqs := f.all()
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	req := reqs[0]
	if req.Path != "/api/sdk/v1/logs" {
		t.Errorf("path %q", req.Path)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer fxk_test" {
		t.Errorf("Authorization %q", got)
	}
	if got := req.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type %q", got)
	}
	sdk := req.Body["sdk"].(map[string]any)
	if sdk["name"] != "fixroom-go" || sdk["version"] != Version {
		t.Errorf("sdk %v", sdk)
	}
	resource := req.Body["resource"].(map[string]any)
	for key, want := range map[string]any{
		"service.name": "billing", "deployment.environment": "production", "service.version": "4f2c9e1",
		"process.runtime.name": "go", "process.runtime.version": runtime.Version(), "region": "eu",
	} {
		if resource[key] != want {
			t.Errorf("resource[%q] = %v, want %v", key, resource[key], want)
		}
	}
	if int(num(resource["process.pid"])) != os.Getpid() {
		t.Errorf("process.pid %v", resource["process.pid"])
	}
	if host, _ := os.Hostname(); host != "" && resource["host.name"] != host {
		t.Errorf("host.name %v", resource["host.name"])
	}
	rec := f.records()[0]
	if rec["level"] != "info" || rec["message"] != "order placed" {
		t.Errorf("record %v", rec)
	}
	ts := num(rec["timestamp"])
	if now := float64(time.Now().UnixMilli()); ts < now-10_000 || ts > now+1000 {
		t.Errorf("timestamp %v is not milliseconds now", rec["timestamp"])
	}
	a := attrs(rec)
	if a["order.id"] != "o_1" || num(a["amount"]) != 42 || a["paid"] != true {
		t.Errorf("attributes %v", a)
	}
	if _, has := rec["exception"]; has {
		t.Errorf("an exception on a plain record: %v", rec)
	}
}

func TestSendsWhenTheBatchIsFull(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{MaxBatchSize: 3})
	for i := 0; i < 3; i++ {
		c.Info("line", "i", i)
	}
	got := f.waitRecords(t, 3)
	if len(f.all()) != 1 || len(got) != 3 {
		t.Errorf("want one batch of 3, got %d requests, %d records", len(f.all()), len(got))
	}
}

func TestSendsOnTheInterval(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{FlushInterval: 30 * time.Millisecond})
	c.Warn("slow")
	got := f.waitRecords(t, 1)
	if got[0]["level"] != "warn" {
		t.Errorf("record %v", got[0])
	}
}

func TestDropsTheOldestPastTheQueueSize(t *testing.T) {
	f := newFake(t)
	warnings := captureWarnings(t)
	c := newTestClient(t, f, Options{MaxQueueSize: 2})
	for i := 0; i < 5; i++ {
		c.Info(fmt.Sprintf("line %d", i))
	}
	if s := c.Stats(); s.Dropped != 3 || s.Queued != 2 {
		t.Errorf("stats %+v", s)
	}
	flush(t, c)
	got := f.records()
	if len(got) != 2 || got[0]["message"] != "line 3" || got[1]["message"] != "line 4" {
		t.Errorf("records %v", got)
	}
	if !strings.Contains(warnings(), "queue is full") {
		t.Errorf("no queue warning: %q", warnings())
	}
}

func TestRetriesAfterAServerError(t *testing.T) {
	f := newFake(t)
	f.setRespond(func(path string, index int) (int, http.Header, string) {
		if index == 0 {
			return http.StatusServiceUnavailable, nil, ""
		}
		return http.StatusOK, nil, `{"accepted":1,"dropped":0}`
	})
	c := newTestClient(t, f, Options{})
	c.Error("db down")
	if err := c.Flush(context.Background()); err == nil {
		t.Fatal("Flush after a 503 returned nil")
	}
	if s := c.Stats(); s.Queued != 1 {
		t.Errorf("the batch was not kept: %+v", s)
	}
	c.mu.Lock()
	wait := time.Until(c.retryAt)
	c.mu.Unlock()
	if wait <= 0 || wait > time.Second {
		t.Errorf("first backoff %v, want about 1 s", wait)
	}
	flush(t, c) // an explicit Flush tries again at once
	if s := c.Stats(); s.Queued != 0 || s.Sent != 1 {
		t.Errorf("stats %+v", s)
	}
	if len(f.records()) != 2 {
		t.Errorf("want the record posted twice, got %d", len(f.records()))
	}
}

func TestHonoursRetryAfter(t *testing.T) {
	f := newFake(t)
	f.setRespond(func(string, int) (int, http.Header, string) {
		return http.StatusTooManyRequests, http.Header{"Retry-After": {"7"}}, ""
	})
	c := newTestClient(t, f, Options{})
	c.Info("x")
	_ = c.Flush(context.Background())
	c.mu.Lock()
	wait := time.Until(c.retryAt)
	c.mu.Unlock()
	if wait < 6*time.Second || wait > 7*time.Second {
		t.Errorf("retry in %v, want 7 s", wait)
	}
}

func TestBacksOffExponentially(t *testing.T) {
	c := &Client{}
	for _, want := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
		c.backOff(0)
		if c.backoff != want {
			t.Fatalf("backoff %v, want %v", c.backoff, want)
		}
	}
	c.backoff = 50 * time.Second
	c.backOff(0)
	if c.backoff != maxBackoff {
		t.Errorf("backoff %v, want the 60 s cap", c.backoff)
	}
}

func TestDropsARefusedBatchAndWarnsOnce(t *testing.T) {
	f := newFake(t)
	warnings := captureWarnings(t)
	f.setRespond(func(string, int) (int, http.Header, string) {
		return http.StatusUnauthorized, nil, `{"error":"Unknown key."}`
	})
	c := newTestClient(t, f, Options{})
	c.Info("a")
	flush(t, c)
	c.Info("b")
	flush(t, c)
	if s := c.Stats(); s.Failed != 2 || s.Queued != 0 {
		t.Errorf("stats %+v", s)
	}
	if got := strings.Count(warnings(), "Fixroom refused"); got != 1 {
		t.Errorf("warned %d times: %q", got, warnings())
	}
	if !strings.Contains(warnings(), "(401): Unknown key.") {
		t.Errorf("warning %q", warnings())
	}
}

func TestDedupeCountsRepeats(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{Dedupe: time.Hour})
	err := errors.New("timeout")
	for i := 0; i < 5; i++ {
		c.Error("sync failed", "err", err) // the same line each time
	}
	flush(t, c)
	if got := f.records(); len(got) != 1 {
		t.Fatalf("sent %d records, want 1", len(got))
	}
	if s := c.Stats(); s.Repeated != 4 {
		t.Errorf("repeated %d", s.Repeated)
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := f.records()
	if len(got) != 2 {
		t.Fatalf("want the repeat count sent on Close, got %v", got)
	}
	a := attrs(got[1])
	if num(a["log.repeated"]) != 4 || num(a["log.repeated_window_ms"]) != 3_600_000 {
		t.Errorf("repeat record %v", a)
	}
}

func TestDedupeSendsTheCountWhenTheWindowEnds(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{Dedupe: 40 * time.Millisecond, FlushInterval: 10 * time.Millisecond})
	for i := 0; i < 3; i++ {
		c.Error("same")
	}
	got := f.waitRecords(t, 2)
	if num(attrs(got[1])["log.repeated"]) != 2 {
		t.Errorf("records %v", got)
	}
}

func TestDedupeOff(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{Dedupe: -1})
	for i := 0; i < 3; i++ {
		c.Error("same")
	}
	flush(t, c)
	if got := len(f.records()); got != 3 {
		t.Errorf("sent %d, want 3", got)
	}
}

func TestCaptureException(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{})
	_, openErr := os.Open("/does/not/exist")
	err := fmt.Errorf("load config: %w", openErr)
	c.CaptureException(err, "file", "config.yaml")
	flush(t, c)
	rec := f.records()[0]
	exc := exception(rec)
	if exc["type"] != "*fmt.wrapError" || exc["message"] != err.Error() {
		t.Errorf("exception %v", exc)
	}
	if rec["message"] != "*fmt.wrapError: "+err.Error() || rec["event"] != "exception" || rec["level"] != "error" {
		t.Errorf("record %v", rec)
	}
	stack := exc["stacktrace"].(string)
	if !strings.HasPrefix(stack, "goroutine ") {
		t.Errorf("stack does not start as Go's does: %q", stack)
	}
	if strings.Contains(stack, "runtime/debug.Stack") || strings.Contains(stack, ".callerStack") {
		t.Errorf("stack keeps the SDK's own frames: %s", stack)
	}
	var pathErr *fs.PathError
	errors.As(err, &pathErr)
	if !strings.Contains(stack, "Caused by: *fs.PathError: "+pathErr.Error()) {
		t.Errorf("no cause line: %s", stack)
	}
	if attrs(rec)["file"] != "config.yaml" {
		t.Errorf("attributes %v", attrs(rec))
	}
}

func TestTheSameErrorIsReportedOnce(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{Dedupe: -1})
	err := errors.New("card declined")
	c.CaptureException(err)
	c.CaptureException(err)                                 // a second layer
	c.CaptureException(fmt.Errorf("checkout: %w", err))     // a layer that wrapped it
	c.CaptureException(errors.New("card declined"))         // a different error
	c.CaptureException(myValueError{"value types compare"}) // no identity: always reported
	c.CaptureException(myValueError{"value types compare"})
	flush(t, c)
	if got := len(f.records()); got != 4 {
		t.Errorf("sent %d records, want 4", got)
	}
}

type myValueError struct{ text string }

func (e myValueError) Error() string { return e.text }

func TestErrorAttributeBecomesTheException(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{})
	c.Error("payment failed", "order.id", 7, "err", errors.New("declined"))
	flush(t, c)
	rec := f.records()[0]
	if rec["message"] != "payment failed" {
		t.Errorf("message %v", rec["message"])
	}
	exc := exception(rec)
	if exc["type"] != "*errors.errorString" || exc["message"] != "declined" {
		t.Errorf("exception %v", exc)
	}
	if attrs(rec)["err"] != "declined" {
		t.Errorf("the error attribute should stay as its message: %v", attrs(rec))
	}
}

func TestAttributePrecedence(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{Attributes: map[string]any{"a": "init", "b": "init", "c": "init", "d": "init"}})
	c.SetUser(User{ID: "u_9", Email: "ana@example.com", Username: "ana", Extra: map[string]any{"plan": "pro", "a": "user"}})
	c.SetAttributes(map[string]any{"b": "set", "gone": "x"})
	c.SetAttributes(map[string]any{"gone": nil})
	log := c.With("c", "child", "d", "child")
	log.Info("hi", "d", "record")
	flush(t, c)
	a := attrs(f.records()[0])
	want := map[string]any{
		"user.id": "u_9", "user.email": "ana@example.com", "user.name": "ana", "user.plan": "pro",
		"a": "init", "b": "set", "c": "child", "d": "record",
	}
	for k, v := range want {
		if a[k] != v {
			t.Errorf("%s = %v, want %v", k, a[k], v)
		}
	}
	if _, has := a["gone"]; has {
		t.Error("a nil SetAttributes value did not remove the key")
	}
	c.SetUser(User{})
	c.Info("signed out")
	flush(t, c)
	if _, has := attrs(f.records()[1])["user.id"]; has {
		t.Error("SetUser(User{}) did not clear the user")
	}
}

func TestBeforeSend(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{BeforeSend: func(r *Record) *Record {
		if r.Message == "drop me" {
			return nil
		}
		if r.Message == "panic" {
			panic("hook bug")
		}
		r.Attributes["password"] = "[redacted]"
		r.Attributes["ch"] = make(chan int) // must not break the batch
		return r
	}})
	c.Info("keep", "password", "hunter2")
	c.Info("drop me")
	c.Info("panic")
	flush(t, c)
	got := f.records()
	if len(got) != 2 {
		t.Fatalf("records %v", got)
	}
	if attrs(got[0])["password"] != "[redacted]" || attrs(got[0])["ch"] != "[chan int]" {
		t.Errorf("attributes %v", attrs(got[0]))
	}
	if got[1]["message"] != "panic" {
		t.Errorf("a panicking hook should send the record unchanged: %v", got[1])
	}
}

func TestMinLevel(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{MinLevel: LevelWarn})
	c.Debug("no")
	c.Info("no")
	c.Warn("yes")
	c.Fatal("yes, and the test is still running")
	flush(t, c)
	if got := len(f.records()); got != 2 {
		t.Errorf("sent %d, want 2", got)
	}
}

func TestDisabledClientsDoNothing(t *testing.T) {
	warnings := captureWarnings(t)
	for _, c := range []*Client{New(Options{Disabled: true}), New(Options{Key: "fxk_x"}), New(Options{Key: "fxk_x", Host: "fixroom.example.com"}), nil} {
		c.Info("x", "k", "v")
		c.CaptureException(errors.New("x"))
		c.SetUser(User{ID: "1"})
		c.SetAttributes(map[string]any{"a": 1})
		if err := c.Flush(context.Background()); err != nil {
			t.Error(err)
		}
		if res := c.Feedback(context.Background(), Feedback{Message: "x"}); res.OK || res.Error == "" {
			t.Errorf("feedback %+v", res)
		}
		if err := c.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}
	w := warnings()
	if !strings.Contains(w, "Key and Host are required") || !strings.Contains(w, "Host must be an http(s) address") {
		t.Errorf("warnings %q", w)
	}
}

func TestCloseSendsAndStops(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{})
	c.Info("last words")
	if err := c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.Info("after close")
	if err := c.Flush(context.Background()); !errors.Is(err, ErrClosed) {
		t.Errorf("Flush after Close: %v", err)
	}
	if err := c.Close(context.Background()); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if got := f.records(); len(got) != 1 || got[0]["message"] != "last words" {
		t.Errorf("records %v", got)
	}
}

func TestCloseGivesUpAtTheDeadline(t *testing.T) {
	block := make(chan struct{})
	f := newFake(t)
	f.setRespond(func(string, int) (int, http.Header, string) {
		<-block
		return http.StatusOK, nil, "{}"
	})
	defer close(block)
	c := newTestClient(t, f, Options{})
	c.Info("stuck")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	if err := c.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Close: %v", err)
	}
	if time.Since(started) > 2*time.Second {
		t.Errorf("Close took %v", time.Since(started))
	}
}

func TestSplitsBodiesOverOneMegabyte(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{MaxBatchSize: 1000})
	big := strings.Repeat("x", 8000)
	for i := 0; i < 200; i++ { // about 1.6 MB together
		c.Info("big", "a", big, "b", big)
	}
	flush(t, c)
	if got := len(f.records()); got != 200 {
		t.Errorf("sent %d records, want 200", got)
	}
	if len(f.all()) < 2 {
		t.Errorf("want the batch split, got %d requests", len(f.all()))
	}
}

func TestConcurrentLogging(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{MaxBatchSize: 7, FlushInterval: 5 * time.Millisecond, MaxQueueSize: 10_000})
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			log := c.With("goroutine", g)
			for i := 0; i < 50; i++ {
				log.Info("tick", "i", i)
				if i%10 == 0 {
					c.SetAttributes(map[string]any{"last": g})
					c.SetUser(User{ID: fmt.Sprint(g)})
				}
			}
		}(g)
	}
	wg.Wait()
	flush(t, c)
	if got := len(f.records()); got != 400 {
		t.Errorf("sent %d, want 400", got)
	}
}

func TestWithBeforeInitLogsAfterInit(t *testing.T) {
	early := With("module", "billing")
	early.Info("before init") // no client yet: dropped
	f := newFake(t)
	c := Init(Options{Key: "fxk_test", Host: f.URL, FlushInterval: time.Hour})
	t.Cleanup(func() {
		_ = c.Close(context.Background())
		defaultClient.Store(nil)
	})
	early.Info("after init")
	Info("package level", "k", "v")
	CaptureException(errors.New("boom"))
	if Default() != c {
		t.Error("Default is not the client Init made")
	}
	if err := Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := f.records()
	if len(got) != 3 || got[0]["message"] != "after init" || attrs(got[0])["module"] != "billing" {
		t.Errorf("records %v", got)
	}
}
