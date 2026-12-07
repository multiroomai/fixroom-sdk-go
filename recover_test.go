package fixroom

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
)

func TestRecoverReportsAndRepanics(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{})
	var repanicked any
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer func() { repanicked = recover() }() // stands in for the crash
		defer c.Recover()
		panic("kaboom")
	}()
	wg.Wait()
	if repanicked != "kaboom" {
		t.Errorf("re-panicked with %v", repanicked)
	}
	// Recover flushed on its own: no Flush here.
	got := f.records()
	if len(got) != 1 {
		t.Fatalf("records %v", got)
	}
	rec, exc := got[0], exception(got[0])
	if rec["level"] != "fatal" || rec["message"] != "panic: kaboom" || exc["type"] != "panic" || attrs(rec)["error.source"] != "panic" {
		t.Errorf("record %v", rec)
	}
	if stack := exc["stacktrace"].(string); !strings.Contains(stack, "panic(") || !strings.Contains(stack, "TestRecoverReportsAndRepanics.func") {
		t.Errorf("stack %s", stack)
	}
}

func TestCapturePanic(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{})
	func() {
		defer func() {
			if r := recover(); r != nil {
				c.CapturePanic(r, "job.id", "j1")
			}
		}()
		var m map[string]int
		m["x"] = 1
	}()
	flush(t, c)
	got := f.records()
	if len(got) != 1 {
		t.Fatalf("records %v", got)
	}
	exc := exception(got[0])
	if got[0]["level"] != "error" || !strings.HasPrefix(exc["type"].(string), "runtime.") || attrs(got[0])["job.id"] != "j1" {
		t.Errorf("record %v", got[0])
	}
}

func TestDisableCaptureErrors(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{DisableCaptureErrors: true})
	func() {
		defer func() { _ = recover() }()
		defer c.Recover()
		panic("quiet")
	}()
	w := &statusRecorder{header: http.Header{}}
	c.Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("quiet") })).
		ServeHTTP(w, mustRequest(t))
	flush(t, c)
	got := f.records()
	if len(got) != 1 || got[0]["event"] != "http.request" || w.code != 500 {
		t.Errorf("want only the request line and a 500, got %d and %v", w.code, got)
	}
}

type statusRecorder struct {
	header http.Header
	code   int
}

func (s *statusRecorder) Header() http.Header         { return s.header }
func (s *statusRecorder) Write(b []byte) (int, error) { return len(b), nil }
func (s *statusRecorder) WriteHeader(code int)        { s.code = code }

func mustRequest(t *testing.T) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), "GET", "http://example.com/", nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestFeedback(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, Options{Service: "web"})
	c.SetUser(User{ID: "u_9", Email: "ana@example.com"})
	c.Info("before the report")
	res := c.Feedback(context.Background(), Feedback{Message: "  The total is wrong  ", Subject: "Wrong total", Name: "Ana"})
	if !res.OK || res.ID != "t_1" || res.Status != 201 || res.Error != "" {
		t.Fatalf("result %+v", res)
	}
	reqs := f.all()
	if len(reqs) != 2 || reqs[0].Path != "/api/sdk/v1/logs" || reqs[1].Path != "/api/sdk/v1/feedback" {
		t.Fatalf("want the queue sent before the feedback, got %v", reqs)
	}
	body := reqs[1].Body
	if body["message"] != "The total is wrong" || body["subject"] != "Wrong total" || body["name"] != "Ana" {
		t.Errorf("body %v", body)
	}
	if _, has := body["email"]; has {
		t.Errorf("an empty email was sent: %v", body)
	}
	if body["user"].(map[string]any)["user.id"] != "u_9" || body["resource"].(map[string]any)["service.name"] != "web" {
		t.Errorf("body %v", body)
	}
	if body["sdk"].(map[string]any)["name"] != "fixroom-go" || reqs[1].Header.Get("Authorization") != "Bearer fxk_test" {
		t.Errorf("sdk %v, auth %q", body["sdk"], reqs[1].Header.Get("Authorization"))
	}
}

func TestFeedbackRefused(t *testing.T) {
	f := newFake(t)
	f.setRespond(func(path string, _ int) (int, http.Header, string) {
		if strings.HasSuffix(path, "/feedback") {
			return http.StatusForbidden, nil, `{"error":"This project does not accept in-app feedback."}`
		}
		return 200, nil, "{}"
	})
	c := newTestClient(t, f, Options{})
	res := c.Feedback(context.Background(), Feedback{Message: "hi"})
	if res.OK || res.Status != 403 || res.Error != "This project does not accept in-app feedback." {
		t.Errorf("result %+v", res)
	}
	if res := c.Feedback(context.Background(), Feedback{Message: "   "}); res.OK || res.Error != "Feedback needs a message." {
		t.Errorf("result %+v", res)
	}
}
