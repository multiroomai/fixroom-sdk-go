package fixroom

import (
	"context"
	"net/http"
)

// Go has no hook for a panic nobody recovers: it ends the process before
// anything else runs. So a goroutine that may panic defers Recover, which
// reports the panic, gives it up to 2 s to reach Fixroom, and lets the
// panic go on as before.

// Recover reports a panic in progress as a fatal record with its stack,
// waits up to 2 s for it to be sent, then panics again with the same value,
// so the program crashes exactly as it would have. Use it as the first
// deferred call of a goroutine (and of main):
//
//	go func() {
//		defer fixroom.Recover()
//		work()
//	}()
//
// It must be deferred directly, as recover only works there. Without a
// panic it does nothing.
func Recover() {
	if r := recover(); r != nil {
		Default().handlePanic(r)
		panic(r)
	}
}

// Recover is the package-level Recover for this client.
func (c *Client) Recover() {
	if r := recover(); r != nil {
		c.handlePanic(r)
		panic(r)
	}
}

// CapturePanic reports a value your own recover returned, at LevelError
// (the program goes on, so it is not fatal), with the stack where it is
// called, which is inside the panicking goroutine's deferred function. It
// neither flushes nor panics again.
//
//	defer func() {
//		if r := recover(); r != nil {
//			fixroom.CapturePanic(r, "job.id", id)
//		}
//	}()
func CapturePanic(v any, args ...any) { Default().CapturePanic(v, args...) }

// CapturePanic is the package-level CapturePanic for this client.
func (c *Client) CapturePanic(v any, args ...any) {
	if v == nil || c == nil || !c.captureErrors {
		return
	}
	c.reportPanic(c.root, LevelError, v, parseRaw(args), "panic")
}

func (c *Client) handlePanic(v any) {
	if c == nil || !c.captureErrors || v == http.ErrAbortHandler {
		return
	}
	if c.reportPanic(c.root, LevelFatal, v, nil, "panic") {
		ctx, cancel := context.WithTimeout(context.Background(), exitFlush)
		defer cancel()
		_ = c.Flush(ctx)
	}
}

// reportPanic sends a recovered value as an exception record.
func (c *Client) reportPanic(l *Logger, level Level, v any, raw map[string]any, source string) bool {
	err, isErr := v.(error)
	if isErr && alreadyReported(err) {
		return false
	}
	exc := panicException(v, callerStack())
	attrs := merge(raw, map[string]any{"error.source": source})
	taken := l.emit(c, level, exceptionMessage(exc), "exception", attrs, exc)
	if taken && isErr {
		markReported(err)
	}
	return taken
}

func parseRaw(args []any) map[string]any {
	raw, _ := parseArgs(args)
	return raw
}
