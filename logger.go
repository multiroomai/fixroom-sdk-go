package fixroom

import (
	"log/slog"
	"time"
)

// badKey is the key of an argument that is not part of a key/value pair,
// as log/slog names it.
const badKey = "!BADKEY"

// Logger logs with a set of attributes attached. Get one from With,
// FromContext or (*Client).With. A Logger made from the package-level With
// (or FromContext outside a request) finds the default client each time it
// logs, so one made before Init, at the top of a file, still logs once Init
// has run. A nil *Logger logs to the default client.
//
// The logging methods take a message and slog-style arguments: alternating
// keys and values ("order.id", 42), slog.Attr values, map[string]any values
// (merged in), and a lone error (kept under "error"). The first error
// among the values becomes the record's exception, with the stack where it
// was logged.
type Logger struct {
	client  *Client        // nil: the default client, looked up per record
	attrs   map[string]any // normalized, never changed after creation
	traceID string
	spanID  string
}

func (l *Logger) target() *Client {
	if l != nil && l.client != nil {
		return l.client
	}
	return Default()
}

func (l *Logger) bound() map[string]any {
	if l == nil {
		return nil
	}
	return l.attrs
}

func (l *Logger) ids(rec *Record) {
	if l != nil {
		rec.TraceID, rec.SpanID = l.traceID, l.spanID
	}
}

// Trace logs at LevelTrace.
func (l *Logger) Trace(msg string, args ...any) { l.log(LevelTrace, msg, args) }

// Debug logs at LevelDebug.
func (l *Logger) Debug(msg string, args ...any) { l.log(LevelDebug, msg, args) }

// Info logs at LevelInfo.
func (l *Logger) Info(msg string, args ...any) { l.log(LevelInfo, msg, args) }

// Warn logs at LevelWarn.
func (l *Logger) Warn(msg string, args ...any) { l.log(LevelWarn, msg, args) }

// Error logs at LevelError.
func (l *Logger) Error(msg string, args ...any) { l.log(LevelError, msg, args) }

// Fatal logs at LevelFatal. Unlike log.Fatal it does not exit: call Close,
// then os.Exit, yourself.
func (l *Logger) Fatal(msg string, args ...any) { l.log(LevelFatal, msg, args) }

// Log logs at the given level, one of the Level constants.
func (l *Logger) Log(level Level, msg string, args ...any) { l.log(level, msg, args) }

// CaptureException reports an error at LevelError with its type, message,
// the stack where it was captured and the chain of errors it wraps, like
// Sentry's CaptureException. The same error value is reported once,
// however many layers capture it (see the package README). A nil error is
// ignored.
func (l *Logger) CaptureException(err error, args ...any) { l.capture(LevelError, err, args) }

// CaptureExceptionLevel is CaptureException at another level, e.g. LevelFatal.
func (l *Logger) CaptureExceptionLevel(level Level, err error, args ...any) {
	l.capture(level, err, args)
}

// With returns a Logger that adds these attributes to everything it logs,
// e.g. With("job.id", id). Its attributes win over the client's and the
// user's; a record's own win over them.
func (l *Logger) With(args ...any) *Logger {
	raw, _ := parseArgs(args)
	out := &Logger{attrs: merge(l.bound(), normalizeAttrs(raw))}
	if l != nil {
		out.client, out.traceID, out.spanID = l.client, l.traceID, l.spanID
	}
	return out
}

func (l *Logger) log(level Level, msg string, args []any) {
	c := l.target()
	if !c.accepts(level) {
		return
	}
	raw, errValue := parseArgs(args)
	rec := &Record{Time: time.Now(), Level: level, Message: msg, Attributes: merge(l.bound(), normalizeAttrs(raw))}
	l.ids(rec)
	if errValue != nil {
		rec.Exception = exceptionOf(errValue, callerStack())
	}
	c.enqueue(rec)
}

func (l *Logger) capture(level Level, err error, args []any) {
	if err == nil {
		return
	}
	c := l.target()
	if !c.accepts(level) || alreadyReported(err) {
		return
	}
	raw, _ := parseArgs(args)
	exc := exceptionOf(err, callerStack())
	rec := &Record{
		Time:       time.Now(),
		Level:      level,
		Message:    exceptionMessage(exc),
		Attributes: merge(l.bound(), normalizeAttrs(raw)),
		Event:      "exception",
		Exception:  exc,
	}
	l.ids(rec)
	if c.enqueue(rec) {
		markReported(err)
	}
}

// emit sends a record the SDK built itself (request lines, panics).
func (l *Logger) emit(c *Client, level Level, msg, event string, raw map[string]any, exc *Exception) bool {
	if !c.accepts(level) {
		return false
	}
	rec := &Record{Time: time.Now(), Level: level, Message: msg, Attributes: merge(l.bound(), normalizeAttrs(raw)), Event: event, Exception: exc}
	l.ids(rec)
	return c.enqueue(rec)
}

// parseArgs reads slog-style arguments into raw attributes, and returns
// the first error among the values.
func parseArgs(args []any) (map[string]any, error) {
	if len(args) == 0 {
		return nil, nil
	}
	raw := make(map[string]any, len(args)/2+1)
	var first error
	note := func(key string, value any) {
		raw[key] = value
		if first == nil {
			if err, ok := value.(error); ok && err != nil {
				first = err
			}
		}
	}
	for i := 0; i < len(args); i++ {
		switch arg := args[i].(type) {
		case string:
			if i+1 < len(args) {
				note(arg, args[i+1])
				i++
			} else {
				note(badKey, arg)
			}
		case slog.Attr:
			flattenAttr("", nil, arg, nil, note)
		case []slog.Attr:
			for _, a := range arg {
				flattenAttr("", nil, a, nil, note)
			}
		case map[string]any:
			for _, k := range sortedKeys(arg) {
				note(k, arg[k])
			}
		case error:
			note("error", arg)
		default:
			note(badKey, arg)
		}
	}
	return raw, first
}

// flattenAttr turns an slog.Attr into dotted keys: a group's attributes
// become "group.key". replace, when set, is slog's ReplaceAttr.
func flattenAttr(prefix string, groups []string, a slog.Attr, replace func([]string, slog.Attr) slog.Attr, note func(string, any)) {
	a.Value = a.Value.Resolve()
	if a.Value.Kind() == slog.KindGroup {
		attrs := a.Value.Group()
		if len(attrs) == 0 {
			return
		}
		next, nextGroups := prefix, groups
		if a.Key != "" {
			next = prefix + a.Key + "."
			nextGroups = append(append([]string(nil), groups...), a.Key)
		}
		for _, inner := range attrs {
			flattenAttr(next, nextGroups, inner, replace, note)
		}
		return
	}
	if replace != nil {
		a = replace(groups, a)
		a.Value = a.Value.Resolve()
		if a.Key == "" {
			return
		}
	}
	if a.Equal(slog.Attr{}) {
		return
	}
	note(prefix+a.Key, a.Value.Any())
}
