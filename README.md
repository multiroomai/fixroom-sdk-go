# Fixroom Go SDK

Send logs and errors from a Go service to a Fixroom project, the way you
would with PostHog or Sentry. No OpenTelemetry, and nothing outside the
standard library. Go 1.21 or later.

```go
import fixroom "github.com/multiroomai/fixroom-sdk-go"

func main() {
	client := fixroom.Init(fixroom.Options{
		Key:     os.Getenv("FIXROOM_KEY"), // fxk_…, from Project → Logs Monitoring → Fixroom SDK
		Host:    "https://fixroom.example.com",
		Service: "checkout-api",
		Release: os.Getenv("GIT_SHA"),
	})
	defer client.Close(context.Background()) // sends what is queued, within 2 s

	fixroom.Info("order placed", "order.id", 42)
	fixroom.Error("payment failed", "order.id", 42, "err", err) // an error among the values becomes the exception
	fixroom.CaptureException(err, "order.id", 42)              // with its type, stack and wrapped errors

	log := fixroom.With("module", "billing") // bound attributes; fine before Init
	log.Warn("slow query", "ms", 1200)

	fixroom.SetUser(fixroom.User{ID: user.ID, Email: user.Email}) // on every record from now on; User{} on sign-out
	fixroom.SetAttributes(map[string]any{"tenant": "acme"})       // likewise; a nil value removes one
}
```

Arguments are slog-style: alternating keys and values, `slog.Attr` values,
and `map[string]any` values, which are merged in. `Trace`, `Debug`, `Info`,
`Warn`, `Error` and `Fatal` exist at package level (the default client),
on the `*Client`, and on a `*Logger`. `Fatal` only logs at the fatal
level: unlike `log.Fatal` it does not exit, so call `Close` and then
`os.Exit` yourself.

## What it does

- Batches records (50, or every 2 s) on one background goroutine and posts
  plain JSON to `<host>/api/sdk/v1/logs`. Logging never waits on the
  network and never panics into your code.
- Retries with exponential backoff (1 s doubling to 60 s, or the
  `Retry-After` Fixroom sends) while Fixroom is unreachable or answers
  429/5xx, and holds at most `MaxQueueSize` records (default 1000), dropping
  the oldest and counting them. A 400/401/413 is not retried: the batch is
  dropped and one warning goes to stderr.
- Sends the same error once a minute (`Dedupe`). Repeats are counted and
  sent as one record with `log.repeated` when the minute ends, so an error
  in a hot loop cannot use up the key's rate limit.
- Reports the same error value once, however many layers capture it. In Go
  each layer usually wraps the error on its way up, so a capture is skipped
  when the error, or anything it wraps, was captured in the last few
  seconds. Only pointer errors have an identity to compare; sentinels such
  as `io.EOF` are pointers too and recur legitimately, which is why this
  lasts seconds and not forever.
- Describes an exception with its concrete type (`*fs.PathError`), its
  message, the goroutine's stack where it was captured (in Go's own format,
  without the SDK's frames), and the `errors.Unwrap` chain as
  `Caused by: <type>: <message>` lines.
- Turns attribute values into JSON safely: `time.Time` as RFC 3339,
  errors as their message, `fmt.Stringer` through `String()`, structs as
  `encoding/json` would write them. Strings stop at 8192 characters,
  nesting at 5 levels, maps and slices at 50 entries. Cycles, nil pointers
  with methods, channels and functions never panic.
- Sends nothing but your records, and only to `Host`.

## Options

| Option | Default | |
| --- | --- | --- |
| `Key` | required | The project's SDK key (`fxk_…`). |
| `Host` | required | Fixroom's URL, `https://…`. |
| `Service` | key name | `service.name` for grouping. |
| `Environment` | key's environment | `deployment.environment`. |
| `Release` | | `service.version`. |
| `Resource` | | More attributes sent once per batch. The SDK adds `process.runtime.name` (`go`), `process.runtime.version`, `process.pid` and `host.name`. |
| `Attributes` | | Attributes on every record. |
| `MinLevel` | `LevelDebug` | `LevelTrace` … `LevelFatal`. |
| `DisableCaptureErrors` | `false` | Stop `Recover`, `CapturePanic` and the middleware from reporting panics. |
| `FlushInterval` | 2 s | How long a record may wait. |
| `MaxBatchSize` | 50 | At most 1000. |
| `MaxQueueSize` | 1000 | |
| `Dedupe` | 60 s | The window for `error` and `fatal` records; negative turns it off. |
| `BeforeSend` | | `func(*fixroom.Record) *fixroom.Record`, to redact, or return nil to drop. |
| `Disabled` | `false` | Every call becomes a no-op, e.g. in tests. |
| `Debug` | `false` | Print what the SDK is doing to stderr. |
| `HTTPClient` | 10 s timeout | The client that sends. Each request also has a 10 s deadline. |

Without `Key` or `Host` the client is a no-op and prints one warning, so a
missing environment variable never stops the service. Attributes win in
this order, lowest first: the user, `Attributes` and `SetAttributes`, the
logger's `With`, the record's own.

## slog

```go
slog.SetDefault(slog.New(fixroom.NewSlogHandler(&slog.HandlerOptions{AddSource: true})))

slog.Info("order placed", "order.id", 42)
slog.Error("payment failed", "err", err) // an error-valued attribute, any key, becomes the exception
```

To keep logging to stdout as well, `Tee` hands every record to several
handlers:

```go
slog.SetDefault(slog.New(fixroom.Tee(
	slog.NewJSONHandler(os.Stdout, nil),
	fixroom.NewSlogHandler(nil),
)))
```

Groups become dotted keys (`WithGroup("db")` then `"ms"` is `db.ms`).
Levels map to Fixroom's: below `slog.LevelDebug` is trace, above
`slog.LevelError` is fatal (`fixroom.SlogLevelTrace` and
`fixroom.SlogLevelFatal` name them). `AddSource` sends the caller as
`code.filepath`, `code.lineno` and `code.function`. `ReplaceAttr` applies to
every attribute but the built-in time, level and message. With no `Level`
in the options, the client's `MinLevel` decides.

`NewSlogHandler` uses the default client, looked up per record, so it may
be made before `Init`; `client.SlogHandler(opts)` uses a given one. The
SDK's own warnings go straight to stderr, never through `log` or `slog`, so
pointing slog's default at this handler cannot loop.

### Context

The `ctx` given to a slog call adds what the context carries:

```go
ctx = fixroom.ContextWith(ctx, "job.id", job.ID)              // attributes
ctx = fixroom.ContextWithTrace(ctx, traceID, spanID)            // hex ids, as OpenTelemetry writes them
slog.InfoContext(ctx, "job started")                            // carries job.id, traceId and spanId
fixroom.FromContext(ctx).Info("the same, without slog")
```

## net/http

```go
mux := http.NewServeMux()
mux.HandleFunc("GET /orders/{id}", func(w http.ResponseWriter, r *http.Request) {
	fixroom.FromContext(r.Context()).Info("loading order") // carries request.id
	slog.InfoContext(r.Context(), "so does this")          // through the SDK's handler
})

http.ListenAndServe(":8080", fixroom.Middleware(mux,
	fixroom.WithIgnore(func(r *http.Request) bool { return r.URL.Path == "/health" }),
))
```

The middleware gives each request a `request.id` (the caller's
`X-Request-ID` when it is a sensible one, and answered in the same header),
puts it with `http.request.method` and `url.path` in the request's context,
and logs each request when the handler returns: `GET /orders/{id} 200`, with
event `http.request`, the route, status and `http.server.request.duration_ms`.
5xx is `error`, 4xx `warn`, the rest `info`. Query strings are never
recorded. A panic in a handler is reported as an error with the request's
attributes and stack, and answered with 500 when nothing was written yet;
`WithRepanic()` lets it go on to the server afterwards.
`http.ErrAbortHandler` is let through untouched. `WithoutRequestLogs()` keeps
the context and the panic reports and drops the request lines.

The route is `http.ServeMux`'s pattern from Go 1.23 on. For other routers,
`WithRoute` names it after the handler has run. The wrapped
`ResponseWriter` keeps `http.Flusher` and `http.Hijacker` and unwraps for
`http.ResponseController`.

Other routers and frameworks are `http.Handler`s too:

```go
// chi, gorilla/mux
r.Use(fixroom.NewMiddleware(fixroom.WithRoute(func(r *http.Request) string {
	return chi.RouteContext(r.Context()).RoutePattern() // chi only
})))

// echo
e.Use(echo.WrapMiddleware(fixroom.NewMiddleware()))

// gin: wrap the engine itself
http.ListenAndServe(":8080", fixroom.Middleware(engine))
```

## Goroutines and panics

Go has no hook for a panic nobody recovers: it ends the process before
anything else runs. Defer `fixroom.Recover()` first in `main` and in each
goroutine that may panic. It reports the panic as `fatal` with its stack,
waits up to 2 s for it to reach Fixroom, then panics again with the same
value, so the program crashes exactly as it would have:

```go
go func() {
	defer fixroom.Recover()
	processQueue()
}()
```

When you recover yourself and carry on, `fixroom.CapturePanic(r, "job.id",
id)` reports the value as an `error` and does nothing else.

## Feedback

Let users report a problem from inside the app, and it arrives in the
project's Tickets Room:

```go
result := fixroom.SendFeedback(ctx, fixroom.Feedback{Message: form.Message, Email: form.Email})
if !result.OK {
	return errors.New(result.Error)
}
```

(`client.Feedback(ctx, …)` on a `*Client`; the package-level function is
`SendFeedback` only because `Feedback` is the type.) What is queued is sent
first, so the ticket finds the latest logs. The ticket carries the
resource (service, release) and the user from `SetUser()`, whose email
and name Fixroom uses when the feedback leaves them out. It never panics
and returns `OK` and `ID`, or `Status` and `Error`.

The project must accept in-app feedback first (Project Settings → Tickets
Room → In-app feedback). Each key may open 30 tickets an hour
(`FIXROOM_FEEDBACK_MAX_PER_HOUR` on the Fixroom host); past that, the
answer is 429.

## Shutdown

Records wait in memory for up to `FlushInterval`, so send them before the
process ends:

```go
defer client.Close(context.Background()) // in main: at most 2 s when ctx has no deadline
```

`Close` sends what is queued, including the counts dedupe held back, then
stops the client. `Flush(ctx)` sends without stopping, e.g. at the end of a
serverless invocation or a CLI command; it returns an error when records
stay queued for a retry. A deferred call does not run on `os.Exit` or
`log.Fatal`: close first, then exit. For SIGTERM, use
`signal.NotifyContext` and return from `main` as usual.

## Keys

A key belongs to one Fixroom project, and it alone decides where records
are stored. It can only add logs to that project, under its rate limit.
Keep it in the environment, not in the code, and rotate it from the
project's Logs Monitoring tab if it leaks; the old key stops at once.

## Install

From GitHub, through the public module proxy:

```sh
go get github.com/multiroomai/fixroom-sdk-go@latest
```

```go
import fixroom "github.com/multiroomai/fixroom-sdk-go"
```

The package is named `fixroom`, so the alias is only there for readers.

Or from your own Fixroom host, which serves the Go SDK it was built with as
a module at `<FIXROOM_PUBLIC_URL>/sdk/fixroom` (the project's Logs
Monitoring tab → Setup guide shows the address filled in):

```sh
GOPRIVATE=fixroom.example.com go get fixroom.example.com/sdk/fixroom@v0.1.1
```

```go
import "fixroom.example.com/sdk/fixroom"
```

`GOPRIVATE` makes the go command fetch the module from your Fixroom host
directly, and keeps it off `proxy.golang.org` and the public checksum
database, which cannot reach a private host. Your `go.sum` still records
the module's hash, so every build gets exactly this version. CI needs the
same setting: `go env -w GOPRIVATE=fixroom.example.com` once on the
machine, or `GOPRIVATE` as an environment variable in the pipeline.

### Releasing a version

Bump `Version` in `version.go`, then push a `v<version>` tag: the release
workflow checks that the two agree and runs the tests, and the module proxy
serves the tag. A host serves the same code under its own import path by
rewriting only the `module` line of `go.mod`, which is why the package is
one directory and nothing in it imports the module's own path (the examples
are in `package fixroom` for that reason). A version never changes once
released.

```sh
go vet ./... && go test -race ./...
```

## Wire format

The SDK posts what every Fixroom SDK posts ([PROTOCOL.md](PROTOCOL.md)): `{"sdk": {"name": "fixroom-go", "version": "0.1.1"},
"resource": {…}, "logs": [{"timestamp": <ms>, "level": "error", "message":
"…", "attributes": {…}, "exception": {"type": "…", "message": "…",
"stacktrace": "…"}}]}` with `Authorization: Bearer fxk_…`.
