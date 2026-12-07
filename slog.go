package fixroom

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"time"
)

// Levels for slog beyond its own four, mapped to Fixroom's trace and fatal.
const (
	// SlogLevelTrace is below slog.LevelDebug; records at or below it are
	// sent as trace.
	SlogLevelTrace = slog.LevelDebug - 4
	// SlogLevelFatal is above slog.LevelError; records above LevelError are
	// sent as fatal. Logging at it does not exit.
	SlogLevelFatal = slog.LevelError + 4
)

// SlogHandler is a slog.Handler that sends records to Fixroom. Groups
// become dotted keys ("http.status"); an error-valued attribute (any key,
// usually "err") becomes the record's exception; with AddSource the
// caller is sent as code.filepath, code.lineno and code.function; and the
// ctx passed to the slog call adds what ContextWith, ContextWithTrace and
// the HTTP middleware put there (request.id, trace ids).
//
// Make one with NewSlogHandler or (*Client).SlogHandler.
type SlogHandler struct {
	client  *Client // nil: the default client, looked up per record
	opts    slog.HandlerOptions
	attrs   map[string]any // from WithAttrs, flattened and normalized
	errAttr error          // the first error among them
	prefix  string         // the open groups, as "a.b."
	groups  []string
}

// NewSlogHandler returns a handler for the default client, looked up per
// record, so it may be made before Init. opts may be nil. Level filters
// as in slog; when it is nil, the client's MinLevel decides (debug by
// default). ReplaceAttr is applied to every attribute except the built-in
// time, level, message and source.
//
//	slog.SetDefault(slog.New(fixroom.NewSlogHandler(nil)))
func NewSlogHandler(opts *slog.HandlerOptions) *SlogHandler {
	return newSlogHandler(nil, opts)
}

// SlogHandler returns a handler for this client. See NewSlogHandler.
func (c *Client) SlogHandler(opts *slog.HandlerOptions) *SlogHandler {
	if c == nil {
		c = noopClient
	}
	return newSlogHandler(c, opts)
}

func newSlogHandler(c *Client, opts *slog.HandlerOptions) *SlogHandler {
	h := &SlogHandler{client: c}
	if opts != nil {
		h.opts = *opts
	}
	return h
}

func (h *SlogHandler) target() *Client {
	if h.client != nil {
		return h.client
	}
	return Default()
}

// Enabled reports whether a record at this level would be sent.
func (h *SlogHandler) Enabled(_ context.Context, level slog.Level) bool {
	if h.opts.Level != nil && level < h.opts.Level.Level() {
		return false
	}
	return h.target().accepts(levelFromSlog(level))
}

// Handle sends one record. It never returns an error: sending happens
// later, in the background.
func (h *SlogHandler) Handle(ctx context.Context, r slog.Record) error {
	c := h.target()
	level := levelFromSlog(r.Level)
	if !c.accepts(level) {
		return nil
	}
	raw := map[string]any{}
	errValue := h.errAttr
	note := func(key string, value any) {
		raw[key] = value
		if errValue == nil {
			if err, ok := value.(error); ok && err != nil {
				errValue = err
			}
		}
	}
	r.Attrs(func(a slog.Attr) bool {
		flattenAttr(h.prefix, h.groups, a, h.opts.ReplaceAttr, note)
		return true
	})
	s := scopeFrom(ctx)
	var scoped map[string]any
	if s != nil {
		scoped = s.attrs
	}
	attrs := merge(scoped, h.attrs, normalizeAttrs(raw))
	if h.opts.AddSource && r.PC != 0 {
		frame, _ := runtime.CallersFrames([]uintptr{r.PC}).Next()
		if frame.File != "" {
			attrs = merge(attrs, map[string]any{
				"code.filepath": frame.File,
				"code.lineno":   frame.Line,
				"code.function": frame.Function,
			})
		}
	}
	t := r.Time
	if t.IsZero() {
		t = time.Now()
	}
	rec := &Record{Time: t, Level: level, Message: r.Message, Attributes: attrs}
	if s != nil {
		rec.TraceID, rec.SpanID = s.traceID, s.spanID
	}
	if errValue != nil {
		rec.Exception = exceptionOf(errValue, callerStack())
	}
	c.enqueue(rec)
	return nil
}

// WithAttrs returns a handler that adds these attributes to every record.
func (h *SlogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	next := *h
	raw := map[string]any{}
	flattenAll(h.prefix, h.groups, attrs, h.opts.ReplaceAttr, func(key string, value any) {
		raw[key] = value
		if next.errAttr == nil {
			if err, ok := value.(error); ok && err != nil {
				next.errAttr = err
			}
		}
	})
	next.attrs = merge(h.attrs, normalizeAttrs(raw))
	return &next
}

// WithGroup returns a handler whose later attributes are keyed under name,
// as "name.key".
func (h *SlogHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	next := *h
	next.prefix = h.prefix + name + "."
	next.groups = append(append([]string(nil), h.groups...), name)
	return &next
}

func flattenAll(prefix string, groups []string, attrs []slog.Attr, replace func([]string, slog.Attr) slog.Attr, note func(string, any)) {
	for _, a := range attrs {
		flattenAttr(prefix, groups, a, replace, note)
	}
}

// levelFromSlog maps slog's levels onto Fixroom's: below Debug is trace,
// above Error is fatal.
func levelFromSlog(level slog.Level) Level {
	switch {
	case level < slog.LevelDebug:
		return LevelTrace
	case level < slog.LevelInfo:
		return LevelDebug
	case level < slog.LevelWarn:
		return LevelInfo
	case level < slog.LevelError:
		return LevelWarn
	case level == slog.LevelError:
		return LevelError
	}
	return LevelFatal
}

// Tee returns a handler that hands every record to each of handlers, e.g.
// to keep logging to stdout while sending to Fixroom:
//
//	slog.SetDefault(slog.New(fixroom.Tee(
//		slog.NewTextHandler(os.Stdout, nil),
//		fixroom.NewSlogHandler(nil),
//	)))
func Tee(handlers ...slog.Handler) slog.Handler {
	return teeHandler(append([]slog.Handler(nil), handlers...))
}

type teeHandler []slog.Handler

func (t teeHandler) Enabled(ctx context.Context, level slog.Level) bool {
	for _, h := range t {
		if h.Enabled(ctx, level) {
			return true
		}
	}
	return false
}

func (t teeHandler) Handle(ctx context.Context, r slog.Record) error {
	var errs []error
	for _, h := range t {
		if h.Enabled(ctx, r.Level) {
			if err := h.Handle(ctx, r.Clone()); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (t teeHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make(teeHandler, len(t))
	for i, h := range t {
		out[i] = h.WithAttrs(attrs)
	}
	return out
}

func (t teeHandler) WithGroup(name string) slog.Handler {
	out := make(teeHandler, len(t))
	for i, h := range t {
		out[i] = h.WithGroup(name)
	}
	return out
}
