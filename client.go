package fixroom

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// SDKName is sent as sdk.name with every request.
const SDKName = "fixroom-go"

const (
	defaultFlushInterval = 2 * time.Second
	defaultBatchSize     = 50
	maxBatchSize         = 1000
	defaultQueueSize     = 1000
	defaultDedupe        = 60 * time.Second
	requestTimeout       = 10 * time.Second
	maxBackoff           = 60 * time.Second
	exitFlush            = 2 * time.Second
	// maxRepeatKeys bounds the distinct errors tracked for dedupe; past it
	// the oldest is reported and forgotten.
	maxRepeatKeys = 200
	// maxBody is Fixroom's limit on a request body.
	maxBody = 1 << 20
)

// ErrClosed is returned by Flush on a client that Close has stopped.
var ErrClosed = errors.New("fixroom: the client is closed")

// Client sends records to one Fixroom project. Make one with Init (which
// also makes it the package's default) or New. A Client is safe for
// concurrent use; its zero value is not usable.
type Client struct {
	opts          Options
	enabled       bool
	minRank       int
	captureErrors bool
	dedupe        time.Duration
	root          *Logger
	resource      map[string]any
	logsURL       string
	feedbackURL   string
	httpc         *http.Client

	stopped atomic.Bool

	mu      sync.Mutex
	queue   []*Record
	firstAt time.Time // when the oldest waiting record arrived
	backoff time.Duration
	retryAt time.Time
	// user and attrs are replaced, never changed in place, so a record can
	// hold on to them after the lock is released.
	user    map[string]any
	attrs   map[string]any
	repeats map[string]*repeat
	stats   Stats

	warnMu sync.Mutex
	warned map[string]bool

	wake      chan struct{}
	flushc    chan chan error
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	closeOnce sync.Once
}

type repeat struct {
	until time.Time
	count int
	rec   *Record
	timer *time.Timer
}

type outcome int

const (
	outcomeSent outcome = iota
	outcomeRetry
	outcomeRefused
)

// New makes a client without making it the default; most apps want Init.
// With Disabled set, or without Key or Host (which also prints one
// warning), the client is a no-op. Otherwise it starts one background
// goroutine, which runs until Close.
func New(opts Options) *Client {
	c := &Client{opts: opts, warned: map[string]bool{}, repeats: map[string]*repeat{}}
	c.root = &Logger{client: c}
	if opts.Disabled {
		return c
	}
	host := strings.TrimRight(strings.TrimSpace(opts.Host), "/")
	if opts.Key == "" || host == "" {
		c.warnOnce("config", "Key and Host are required; the SDK is disabled.")
		return c
	}
	if u, err := url.Parse(host); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		c.warnOnce("config", fmt.Sprintf("Host must be an http(s) address, not %q; the SDK is disabled.", opts.Host))
		return c
	}
	if c.opts.FlushInterval <= 0 {
		c.opts.FlushInterval = defaultFlushInterval
	}
	if c.opts.MaxBatchSize <= 0 {
		c.opts.MaxBatchSize = defaultBatchSize
	}
	c.opts.MaxBatchSize = min(c.opts.MaxBatchSize, maxBatchSize)
	if c.opts.MaxQueueSize <= 0 {
		c.opts.MaxQueueSize = defaultQueueSize
	}
	switch {
	case opts.Dedupe == 0:
		c.dedupe = defaultDedupe
	case opts.Dedupe > 0:
		c.dedupe = opts.Dedupe
	}
	c.minRank = opts.MinLevel.rank()
	if c.minRank < 0 {
		c.minRank = LevelDebug.rank()
	}
	c.captureErrors = !opts.DisableCaptureErrors
	c.logsURL = host + "/api/sdk/v1/logs"
	c.feedbackURL = host + "/api/sdk/v1/feedback"
	c.httpc = opts.HTTPClient
	if c.httpc == nil {
		c.httpc = &http.Client{Timeout: requestTimeout}
	}
	c.attrs = normalizeAttrs(opts.Attributes)
	c.resource = buildResource(opts)
	c.wake = make(chan struct{}, 1)
	c.flushc = make(chan chan error)
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.done = make(chan struct{})
	c.enabled = true
	go c.run()
	return c
}

func buildResource(opts Options) map[string]any {
	resource := map[string]any{
		"process.runtime.name":    "go",
		"process.runtime.version": runtime.Version(),
		"process.pid":             os.Getpid(),
	}
	if host, err := os.Hostname(); err == nil && host != "" {
		resource["host.name"] = host
	}
	if opts.Service != "" {
		resource["service.name"] = opts.Service
	}
	if opts.Environment != "" {
		resource["deployment.environment"] = opts.Environment
	}
	if opts.Release != "" {
		resource["service.version"] = opts.Release
	}
	for k, v := range normalizeAttrs(opts.Resource) {
		resource[k] = v
	}
	return resource
}

// Stats counts what the client has done.
func (c *Client) Stats() Stats {
	if c == nil {
		return Stats{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.stats
	s.Queued = len(c.queue)
	return s
}

// SetUser puts who is using the app on every record from now on (user.id,
// user.email, user.name, user.<key>). SetUser(User{}) clears it, e.g. after
// they sign out. Keep it to what you need to find their errors: it is
// stored with the logs.
func (c *Client) SetUser(u User) {
	if c == nil {
		return
	}
	raw := map[string]any{}
	for k, v := range u.Extra {
		if v != nil {
			raw["user."+k] = v
		}
	}
	if u.ID != "" {
		raw["user.id"] = u.ID
	}
	if u.Email != "" {
		raw["user.email"] = u.Email
	}
	if u.Username != "" {
		raw["user.name"] = u.Username
	}
	user := normalizeAttrs(raw)
	c.mu.Lock()
	c.user = user
	c.mu.Unlock()
}

// SetAttributes adds attributes to every record from now on, e.g.
// {"tenant": "acme"}. A nil value removes that key.
func (c *Client) SetAttributes(attrs map[string]any) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	next := make(map[string]any, len(c.attrs)+len(attrs))
	for k, v := range c.attrs {
		next[k] = v
	}
	for k, v := range attrs {
		if v == nil {
			delete(next, k)
		} else {
			next[k] = normalizeSafe(v, 1)
		}
	}
	c.attrs = next
}

// accepts reports whether a record at this level would be kept, before
// any work is spent building it.
func (c *Client) accepts(level Level) bool {
	return c != nil && c.enabled && !c.stopped.Load() && level.rank() >= c.minRank
}

// enqueue takes a built record: adds the user and the client's attributes
// under the record's own, applies dedupe and BeforeSend, and queues it.
// It reports whether the record was taken.
func (c *Client) enqueue(rec *Record) bool {
	if !c.accepts(rec.Level) {
		return false
	}
	c.mu.Lock()
	user, attrs := c.user, c.attrs
	c.mu.Unlock()
	rec.Attributes = merge(user, attrs, rec.Attributes)
	if c.isRepeat(rec) {
		return true
	}
	c.accept(rec)
	return true
}

func (c *Client) accept(rec *Record) {
	if c.opts.BeforeSend != nil {
		out, ok := c.beforeSend(rec)
		if ok && out == nil {
			return
		}
		if ok {
			// Whatever the hook put there must still encode. A new map, as
			// the hook may have handed over one of its own.
			rec = out
			if rec.Attributes != nil {
				attrs := make(map[string]any, len(rec.Attributes))
				for k, v := range rec.Attributes {
					attrs[k] = normalizeSafe(v, 1)
				}
				rec.Attributes = attrs
			}
		}
	}
	c.mu.Lock()
	if c.stopped.Load() {
		c.mu.Unlock()
		return
	}
	c.queue = append(c.queue, rec)
	if len(c.queue) == 1 {
		c.firstAt = time.Now()
	}
	overflow := false
	if excess := len(c.queue) - c.opts.MaxQueueSize; excess > 0 {
		c.queue = c.queue[excess:]
		c.stats.Dropped += excess
		overflow = true
	}
	n := len(c.queue)
	c.mu.Unlock()
	if overflow {
		c.warnOnce("queue", fmt.Sprintf("the queue is full (%d); the oldest records are being dropped.", c.opts.MaxQueueSize))
	}
	if n == 1 || n >= c.opts.MaxBatchSize {
		select {
		case c.wake <- struct{}{}:
		default:
		}
	}
}

func (c *Client) beforeSend(rec *Record) (out *Record, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			c.debugf("BeforeSend panicked (%v); the record is sent unchanged", r)
			out, ok = nil, false
		}
	}()
	return c.opts.BeforeSend(rec), true
}

// ── dedupe ─────────────────────────────────────────────────────────────

// isRepeat reports whether the record repeats an error already sent in
// this window; it is then counted instead of sent.
func (c *Client) isRepeat(rec *Record) bool {
	if c.dedupe <= 0 || rec.Level.rank() < LevelError.rank() {
		return false
	}
	key := fingerprint(rec)
	now := time.Now()
	var due []*Record
	c.mu.Lock()
	if seen := c.repeats[key]; seen != nil {
		if now.Before(seen.until) {
			seen.count++
			c.stats.Repeated++
			if seen.timer == nil {
				seen.timer = time.AfterFunc(seen.until.Sub(now), func() { c.reportRepeats(key) })
			}
			c.mu.Unlock()
			return true
		}
		due = append(due, c.takeRepeatLocked(key))
	}
	if len(c.repeats) >= maxRepeatKeys {
		oldestKey, oldest := "", time.Time{}
		for k, r := range c.repeats {
			if oldestKey == "" || r.until.Before(oldest) {
				oldestKey, oldest = k, r.until
			}
		}
		due = append(due, c.takeRepeatLocked(oldestKey))
	}
	// A copy: BeforeSend may change the record that goes on to be sent.
	c.repeats[key] = &repeat{until: now.Add(c.dedupe), rec: rec.clone()}
	c.mu.Unlock()
	for _, r := range due {
		if r != nil {
			c.accept(r)
		}
	}
	return false
}

// takeRepeatLocked forgets an error's window and returns the record that
// stands for its repeats, if there were any.
func (c *Client) takeRepeatLocked(key string) *Record {
	seen := c.repeats[key]
	if seen == nil {
		return nil
	}
	delete(c.repeats, key)
	if seen.timer != nil {
		seen.timer.Stop()
	}
	if seen.count == 0 || c.stopped.Load() {
		return nil
	}
	out := seen.rec.clone()
	out.Time = time.Now()
	if out.Attributes == nil {
		out.Attributes = map[string]any{}
	}
	out.Attributes["log.repeated"] = seen.count
	out.Attributes["log.repeated_window_ms"] = c.dedupe.Milliseconds()
	return out
}

func (c *Client) reportRepeats(key string) {
	c.mu.Lock()
	rec := c.takeRepeatLocked(key)
	c.mu.Unlock()
	if rec != nil {
		c.accept(rec)
	}
}

func (c *Client) reportAllRepeats() {
	c.mu.Lock()
	var due []*Record
	for key := range c.repeats {
		if rec := c.takeRepeatLocked(key); rec != nil {
			due = append(due, rec)
		}
	}
	c.mu.Unlock()
	for _, rec := range due {
		c.accept(rec)
	}
}

// ── flushing and closing ──────────────────────────────────────────────

// Flush sends everything queued now, even while backing off after a
// failure, and waits until it is sent or ctx is done. It returns nil when
// the queue was sent (or refused by Fixroom, which is not retried), an
// error when records stay queued for a retry, and ctx.Err() when ctx ends
// first. Records held back by dedupe are not sent until their window ends
// or Close.
func (c *Client) Flush(ctx context.Context) error {
	if c == nil || !c.enabled {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	reply := make(chan error, 1)
	select {
	case c.flushc <- reply:
	case <-c.done:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-reply:
		return err
	case <-c.done:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close sends what is queued, including the counts dedupe held back, then
// stops the client: later records are ignored and its goroutine ends. It
// waits until ctx is done, or at most 2 s when ctx has no deadline, so
//
//	defer client.Close(context.Background())
//
// in main is enough. What is still unsent then is lost. Calling Close again
// does nothing.
func (c *Client) Close(ctx context.Context) error {
	if c == nil || !c.enabled {
		return nil
	}
	first := false
	c.closeOnce.Do(func() { first = true })
	if !first {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, exitFlush)
		defer cancel()
	}
	c.reportAllRepeats()
	err := c.Flush(ctx)
	c.mu.Lock()
	c.stopped.Store(true)
	for key, r := range c.repeats {
		if r.timer != nil {
			r.timer.Stop()
		}
		delete(c.repeats, key)
	}
	c.mu.Unlock()
	c.cancel() // ends a request still in flight
	<-c.done
	return err
}

// ── the background goroutine ──────────────────────────────────────────

func (c *Client) run() {
	defer close(c.done)
	for {
		wait, ready := c.nextSend()
		if ready {
			if c.ctx.Err() != nil {
				return
			}
			c.sendBatch()
			continue
		}
		var timer *time.Timer
		var tick <-chan time.Time
		if wait > 0 {
			timer = time.NewTimer(wait)
			tick = timer.C
		}
		select {
		case <-c.ctx.Done():
			stopTimer(timer)
			return
		case reply := <-c.flushc:
			stopTimer(timer)
			reply <- c.drain()
		case <-c.wake:
			stopTimer(timer)
		case <-tick:
		}
	}
}

func stopTimer(t *time.Timer) {
	if t != nil {
		t.Stop()
	}
}

// nextSend says whether a batch is due now, or how long until one is (zero
// when nothing waits).
func (c *Client) nextSend() (time.Duration, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.queue) == 0 {
		return 0, false
	}
	now := time.Now()
	due := c.firstAt.Add(c.opts.FlushInterval)
	if len(c.queue) >= c.opts.MaxBatchSize {
		due = now
	}
	if c.retryAt.After(due) {
		due = c.retryAt
	}
	if !due.After(now) {
		return 0, true
	}
	return due.Sub(now), false
}

// drain sends batches until the queue that was there is sent or Fixroom
// asks to wait. Records logged meanwhile go too, up to one more batch, so a
// busy app cannot keep a Flush going forever.
func (c *Client) drain() error {
	c.mu.Lock()
	budget := len(c.queue) + c.opts.MaxBatchSize
	c.mu.Unlock()
	for budget > 0 && c.ctx.Err() == nil {
		if c.Stats().Queued == 0 {
			return nil
		}
		result, n := c.sendBatch()
		if result == outcomeRetry {
			return fmt.Errorf("fixroom: Fixroom is unreachable or busy; %d record(s) stay queued for a retry", c.Stats().Queued)
		}
		budget -= n
	}
	return nil
}

// sendBatch sends the oldest records, at most a batch, and says how many
// it handled.
func (c *Client) sendBatch() (outcome, int) {
	c.mu.Lock()
	n := min(len(c.queue), c.opts.MaxBatchSize)
	if n == 0 {
		c.mu.Unlock()
		return outcomeSent, 0
	}
	batch := append([]*Record(nil), c.queue[:n]...)
	c.queue = c.queue[n:]
	c.mu.Unlock()

	body, err := c.body(batch)
	// Over Fixroom's 1 MB limit: send the first half, the rest goes back.
	for err == nil && len(body) > maxBody && len(batch) > 1 {
		half := (len(batch) + 1) / 2
		c.requeue(batch[half:])
		batch = batch[:half]
		body, err = c.body(batch)
	}
	var result outcome
	switch {
	case err != nil:
		c.addFailed(len(batch))
		c.warnOnce("encode", "a record could not be encoded and was dropped: "+err.Error())
		result = outcomeRefused
	case len(body) > maxBody:
		c.addFailed(len(batch))
		c.warnOnce("too-large", "a record is larger than Fixroom's 1 MB limit and was dropped.")
		result = outcomeRefused
	default:
		result = c.post(body, len(batch))
		if result == outcomeRetry {
			c.requeue(batch)
		}
	}
	c.mu.Lock()
	if len(c.queue) > 0 {
		c.firstAt = time.Now()
	}
	c.mu.Unlock()
	return result, len(batch)
}

// requeue puts records back at the front, in order, within the queue's
// bound: past it the newest are dropped, as the JavaScript SDK does.
func (c *Client) requeue(recs []*Record) {
	c.mu.Lock()
	defer c.mu.Unlock()
	queue := make([]*Record, 0, len(recs)+len(c.queue))
	queue = append(append(queue, recs...), c.queue...)
	if excess := len(queue) - c.opts.MaxQueueSize; excess > 0 {
		queue = queue[:len(queue)-excess]
		c.stats.Dropped += excess
	}
	c.queue = queue
}

func (c *Client) addFailed(n int) {
	c.mu.Lock()
	c.stats.Failed += n
	c.mu.Unlock()
}

type sdkInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

func (c *Client) body(batch []*Record) ([]byte, error) {
	return json.Marshal(struct {
		SDK      sdkInfo        `json:"sdk"`
		Resource map[string]any `json:"resource"`
		Logs     []*Record      `json:"logs"`
	}{sdkInfo{SDKName, Version}, c.resource, batch})
}

func (c *Client) post(body []byte, n int) outcome {
	ctx, cancel := context.WithTimeout(c.ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.logsURL, bytes.NewReader(body))
	if err != nil {
		c.addFailed(n)
		c.warnOnce("request", "could not build the request: "+err.Error())
		return outcomeRefused
	}
	c.setHeaders(req)
	resp, err := c.httpc.Do(req)
	if err != nil {
		c.debugf("Fixroom is unreachable; will retry: %v", err)
		c.backOff(0)
		return outcomeRetry
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		var answer struct {
			Accepted *int `json:"accepted"`
			Dropped  int  `json:"dropped"`
		}
		_ = json.Unmarshal(data, &answer)
		accepted := n
		if answer.Accepted != nil {
			accepted = *answer.Accepted
		}
		c.mu.Lock()
		c.stats.Sent += accepted
		c.stats.Dropped += answer.Dropped
		c.backoff = 0
		c.retryAt = time.Time{}
		c.mu.Unlock()
		c.debugf("sent %d record(s); Fixroom accepted %d, dropped %d", n, accepted, answer.Dropped)
		return outcomeSent
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		c.debugf("Fixroom answered %d; will retry", resp.StatusCode)
		c.backOff(retryAfter(resp.Header.Get("Retry-After")))
		return outcomeRetry
	default:
		// 400, 401, 413: sending it again would get the same answer.
		c.addFailed(n)
		var answer struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &answer)
		detail := ""
		if answer.Error != "" {
			detail = ": " + answer.Error
		}
		c.warnOnce("status-"+strconv.Itoa(resp.StatusCode), fmt.Sprintf("Fixroom refused %d record(s) (%d)%s", n, resp.StatusCode, detail))
		return outcomeRefused
	}
}

func (c *Client) setHeaders(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.opts.Key)
	req.Header.Set("User-Agent", SDKName+"/"+Version)
}

// backOff waits d before the next send, or doubles the wait (1 s up to 60 s)
// when d is zero.
func (c *Client) backOff(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if d > 0 {
		c.backoff = d
	} else if c.backoff == 0 {
		c.backoff = time.Second
	} else {
		c.backoff = min(c.backoff*2, maxBackoff)
	}
	c.retryAt = time.Now().Add(c.backoff)
}

// retryAfter reads a Retry-After header: seconds, or an HTTP date.
func retryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseFloat(value, 64); err == nil && seconds > 0 {
		return time.Duration(seconds * float64(time.Second))
	}
	if at, err := http.ParseTime(value); err == nil {
		if d := time.Until(at); d > 0 {
			return d
		}
	}
	return 0
}

// ── the SDK's own output ──────────────────────────────────────────────

// warnOutput is where the SDK's warnings go. Never the log package's
// default logger or slog's: once an app calls slog.SetDefault with this
// package's handler, both lead back into the SDK.
var (
	warnMu     sync.Mutex
	warnOutput io.Writer = os.Stderr
)

func writeWarning(line string) {
	warnMu.Lock()
	defer warnMu.Unlock()
	fmt.Fprintln(warnOutput, line)
}

func (c *Client) warnOnce(key, message string) {
	c.warnMu.Lock()
	if c.warned[key] {
		c.warnMu.Unlock()
		return
	}
	c.warned[key] = true
	c.warnMu.Unlock()
	writeWarning("[fixroom] " + message)
}

func (c *Client) debugf(format string, args ...any) {
	if c.opts.Debug {
		writeWarning("[fixroom] " + fmt.Sprintf(format, args...))
	}
}
