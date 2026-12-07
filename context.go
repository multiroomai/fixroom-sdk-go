package fixroom

import "context"

type scopeKey struct{}

// scope is what a context carries for the SDK: request attributes from
// the middleware or ContextWith, and trace ids from ContextWithTrace.
type scope struct {
	client  *Client // the middleware's client; nil for the default
	attrs   map[string]any
	traceID string
	spanID  string
}

func scopeFrom(ctx context.Context) *scope {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(scopeKey{}).(*scope)
	return s
}

// derive copies the context's scope (or starts one) so it can be changed.
func derive(ctx context.Context) *scope {
	if s := scopeFrom(ctx); s != nil {
		copied := *s
		return &copied
	}
	return &scope{}
}

// ContextWithTrace returns a context whose records carry these trace and
// span ids (hex, as OpenTelemetry and W3C traceparent write them): records
// from FromContext(ctx), and slog records logged with this ctx through the
// SDK's handler.
func ContextWithTrace(ctx context.Context, traceID, spanID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	s := derive(ctx)
	s.traceID, s.spanID = traceID, spanID
	return context.WithValue(ctx, scopeKey{}, s)
}

// ContextWith returns a context whose records carry these attributes (the
// same arguments as With), added to any it already carries: records from
// FromContext(ctx), and slog records logged with this ctx through the
// SDK's handler. The middleware puts request.id there this way.
func ContextWith(ctx context.Context, args ...any) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	raw, _ := parseArgs(args)
	s := derive(ctx)
	s.attrs = merge(s.attrs, normalizeAttrs(raw))
	return context.WithValue(ctx, scopeKey{}, s)
}

// FromContext returns a Logger carrying the context's attributes and trace
// ids: inside a request served through Middleware, its request.id, method
// and path. Outside one it is a plain Logger for the default client. It
// never returns nil.
func FromContext(ctx context.Context) *Logger {
	s := scopeFrom(ctx)
	if s == nil {
		return &Logger{}
	}
	return &Logger{client: s.client, attrs: s.attrs, traceID: s.traceID, spanID: s.spanID}
}
