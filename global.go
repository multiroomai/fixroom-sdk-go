package fixroom

import (
	"context"
	"sync/atomic"
)

var (
	defaultClient atomic.Pointer[Client]
	noopClient    = New(Options{Disabled: true})
	// std finds the default client each time it logs.
	std = &Logger{}
)

// Init makes a client and makes it the default, which the package-level
// functions, With, FromContext, NewSlogHandler and Middleware use. Calling
// Init again replaces the default; the previous client is closed in the
// background (2 s to send what it holds).
func Init(opts Options) *Client {
	c := New(opts)
	if old := defaultClient.Swap(c); old != nil && old != c {
		go func() { _ = old.Close(context.Background()) }()
	}
	return c
}

// Default returns the client Init made, or a no-op client before Init.
// It never returns nil.
func Default() *Client {
	if c := defaultClient.Load(); c != nil {
		return c
	}
	return noopClient
}

// Trace logs at LevelTrace through the default client.
func Trace(msg string, args ...any) { std.log(LevelTrace, msg, args) }

// Debug logs at LevelDebug through the default client.
func Debug(msg string, args ...any) { std.log(LevelDebug, msg, args) }

// Info logs at LevelInfo through the default client.
func Info(msg string, args ...any) { std.log(LevelInfo, msg, args) }

// Warn logs at LevelWarn through the default client.
func Warn(msg string, args ...any) { std.log(LevelWarn, msg, args) }

// Error logs at LevelError through the default client. An error among the
// values becomes the record's exception: Error("payment failed", "err", err).
func Error(msg string, args ...any) { std.log(LevelError, msg, args) }

// Fatal logs at LevelFatal through the default client. It does not exit,
// unlike log.Fatal: call Close, then os.Exit, yourself.
func Fatal(msg string, args ...any) { std.log(LevelFatal, msg, args) }

// CaptureException reports an error at LevelError through the default
// client. See (*Logger).CaptureException.
func CaptureException(err error, args ...any) { std.capture(LevelError, err, args) }

// With returns a Logger that adds these attributes to everything it logs
// and finds the default client each time, so it may be made before Init.
func With(args ...any) *Logger { return std.With(args...) }

// SetUser sets the default client's user. See (*Client).SetUser.
func SetUser(u User) { Default().SetUser(u) }

// SetAttributes adds attributes to every record of the default client.
// See (*Client).SetAttributes.
func SetAttributes(attrs map[string]any) { Default().SetAttributes(attrs) }

// SendFeedback sends feedback through the default client. See
// (*Client).Feedback; the name differs only because Feedback is the type.
func SendFeedback(ctx context.Context, f Feedback) FeedbackResult {
	return Default().Feedback(ctx, f)
}

// Flush flushes the default client. See (*Client).Flush.
func Flush(ctx context.Context) error { return Default().Flush(ctx) }

// Close closes the default client. See (*Client).Close.
func Close(ctx context.Context) error { return Default().Close(ctx) }

// The client's own logging methods, for an app that keeps the *Client.

// Trace logs at LevelTrace.
func (c *Client) Trace(msg string, args ...any) { c.logger().log(LevelTrace, msg, args) }

// Debug logs at LevelDebug.
func (c *Client) Debug(msg string, args ...any) { c.logger().log(LevelDebug, msg, args) }

// Info logs at LevelInfo.
func (c *Client) Info(msg string, args ...any) { c.logger().log(LevelInfo, msg, args) }

// Warn logs at LevelWarn.
func (c *Client) Warn(msg string, args ...any) { c.logger().log(LevelWarn, msg, args) }

// Error logs at LevelError.
func (c *Client) Error(msg string, args ...any) { c.logger().log(LevelError, msg, args) }

// Fatal logs at LevelFatal. It does not exit.
func (c *Client) Fatal(msg string, args ...any) { c.logger().log(LevelFatal, msg, args) }

// Log logs at the given level.
func (c *Client) Log(level Level, msg string, args ...any) { c.logger().log(level, msg, args) }

// CaptureException reports an error at LevelError. See (*Logger).CaptureException.
func (c *Client) CaptureException(err error, args ...any) {
	c.logger().capture(LevelError, err, args)
}

// CaptureExceptionLevel reports an error at the given level.
func (c *Client) CaptureExceptionLevel(level Level, err error, args ...any) {
	c.logger().capture(level, err, args)
}

// With returns a Logger bound to this client that adds these attributes to
// everything it logs.
func (c *Client) With(args ...any) *Logger { return c.logger().With(args...) }

// logger is the client's root logger; a nil client gets the no-op one, so
// that a nil *Client never logs to the default by accident.
func (c *Client) logger() *Logger {
	if c == nil {
		return noopClient.root
	}
	return c.root
}
