package fixroom

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// Level is a record's severity, as Fixroom names it.
type Level string

// The levels, lowest first.
const (
	LevelTrace Level = "trace"
	LevelDebug Level = "debug"
	LevelInfo  Level = "info"
	LevelWarn  Level = "warn"
	LevelError Level = "error"
	LevelFatal Level = "fatal"
)

// rank orders the levels; an unknown level is -1.
func (l Level) rank() int {
	switch Level(strings.ToLower(string(l))) {
	case LevelTrace:
		return 0
	case LevelDebug:
		return 1
	case LevelInfo:
		return 2
	case LevelWarn:
		return 3
	case LevelError:
		return 4
	case LevelFatal:
		return 5
	}
	return -1
}

// Options configure a client. Key and Host are required; everything else
// has a default.
type Options struct {
	// Key is the project's SDK key (fxk_…), from the project's Logs
	// Monitoring tab. It alone decides which project the records land in.
	Key string
	// Host is Fixroom's address, e.g. https://fixroom.example.com.
	Host string
	// Service is sent as service.name. Defaults to the key's name in Fixroom.
	Service string
	// Environment is sent as deployment.environment.
	Environment string
	// Release is sent as service.version: a version or commit.
	Release string
	// Resource holds more resource attributes, sent once per batch.
	Resource map[string]any
	// Attributes are added to every record.
	Attributes map[string]any
	// MinLevel drops records below it. Default LevelDebug.
	MinLevel Level
	// DisableCaptureErrors stops Recover, CapturePanic and the HTTP
	// middleware from reporting panics. They still recover, answer 500 and
	// panic again as documented; only the report is left out.
	DisableCaptureErrors bool
	// FlushInterval is how long a record may wait before its batch is sent.
	// Default 2 s.
	FlushInterval time.Duration
	// MaxBatchSize sends a batch at once when this many records wait.
	// Default 50, at most 1000 (Fixroom's limit per request).
	MaxBatchSize int
	// MaxQueueSize bounds the records held while Fixroom is unreachable;
	// past it the oldest are dropped and counted. Default 1000.
	MaxQueueSize int
	// Dedupe is the window in which the same error (level, exception type,
	// message and top stack frame) is sent once; repeats are counted and
	// sent as one record with log.repeated when the window ends. Applies to
	// error and fatal records. Zero means 60 s; a negative value turns it off.
	Dedupe time.Duration
	// BeforeSend may change a record before it leaves the process, e.g. to
	// redact, or return nil to drop it. A panic in it sends the record
	// unchanged.
	BeforeSend func(*Record) *Record
	// Disabled makes every call a no-op, e.g. in tests.
	Disabled bool
	// Debug prints what the SDK does to stderr.
	Debug bool
	// HTTPClient sends the requests. Default: a client with a 10 s timeout.
	// Each request also has its own 10 s deadline.
	HTTPClient *http.Client
}

// Record is one log record as the SDK sends it. BeforeSend receives it.
type Record struct {
	// Time is when the record was logged; sent as milliseconds since the epoch.
	Time time.Time
	// Level is the record's severity.
	Level Level
	// Message is the log line.
	Message string
	// Attributes are the record's attributes, already JSON-safe.
	Attributes map[string]any
	// Event names the kind of record: "exception" for captured errors,
	// "http.request" for the middleware's request lines.
	Event string
	// TraceID and SpanID are hex ids from ContextWithTrace, when set.
	TraceID string
	SpanID  string
	// Exception is set for a captured error.
	Exception *Exception
}

// MarshalJSON writes the record in Fixroom's wire format.
func (r Record) MarshalJSON() ([]byte, error) {
	type wire struct {
		Timestamp  int64          `json:"timestamp"`
		Level      Level          `json:"level"`
		Message    string         `json:"message"`
		Attributes map[string]any `json:"attributes,omitempty"`
		Event      string         `json:"event,omitempty"`
		TraceID    string         `json:"traceId,omitempty"`
		SpanID     string         `json:"spanId,omitempty"`
		Exception  *Exception     `json:"exception,omitempty"`
	}
	ts := r.Time
	if ts.IsZero() {
		ts = time.Now()
	}
	return json.Marshal(wire{ts.UnixMilli(), r.Level, r.Message, r.Attributes, r.Event, r.TraceID, r.SpanID, r.Exception})
}

// clone copies a record and its top-level attributes, so the copy can be
// changed without touching a record another goroutine may be sending.
func (r *Record) clone() *Record {
	out := *r
	if r.Attributes != nil {
		out.Attributes = make(map[string]any, len(r.Attributes))
		for k, v := range r.Attributes {
			out.Attributes[k] = v
		}
	}
	return &out
}

// Exception describes a captured error.
type Exception struct {
	// Type is the error's concrete type, e.g. *fs.PathError.
	Type string `json:"type"`
	// Message is err.Error().
	Message string `json:"message"`
	// Stacktrace is the goroutine's stack where the error was captured,
	// followed by the wrapped errors as "Caused by: <type>: <message>" lines.
	Stacktrace string `json:"stacktrace,omitempty"`
}

// User is who is using the app, for SetUser. It is sent as the user.id,
// user.email, user.name and user.<key> attributes.
type User struct {
	ID       string
	Email    string
	Username string
	// Extra holds more user attributes, sent as user.<key>.
	Extra map[string]any
}

// Feedback is what a user reported from inside the app, for
// (*Client).Feedback and SendFeedback.
type Feedback struct {
	// Message is what they wrote. Required.
	Message string
	// Subject is a short title; Fixroom uses the message's first line when
	// it is empty.
	Subject string
	// Email is where to reach them; SetUser's email when empty.
	Email string
	// Name is their name; SetUser's name when empty.
	Name string
}

// FeedbackResult says whether Fixroom took the feedback: the ticket's id,
// or why not.
type FeedbackResult struct {
	// OK is true when Fixroom created the ticket.
	OK bool
	// ID is the ticket's id when OK.
	ID string
	// Status is Fixroom's HTTP status, zero when it was not reached.
	Status int
	// Error says why the feedback was not taken.
	Error string
}

// Stats counts what a client has done since it started.
type Stats struct {
	// Queued records wait to be sent.
	Queued int
	// Sent records were accepted by Fixroom.
	Sent int
	// Dropped records were lost: the queue was full, or Fixroom's rate
	// limit refused them.
	Dropped int
	// Failed records were refused (400, 401, 413) and not retried.
	Failed int
	// Repeated errors were held back by dedupe and counted instead.
	Repeated int
}
