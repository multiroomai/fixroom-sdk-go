// Package fixroom sends a Go service's logs and errors to a Fixroom project.
//
// It batches records in memory and posts them as plain JSON to
// <host>/api/sdk/v1/logs from one background goroutine, so logging never
// blocks on the network and never panics into the application. It has no
// dependencies outside the standard library and no OpenTelemetry.
//
//	client := fixroom.Init(fixroom.Options{
//		Key:     os.Getenv("FIXROOM_KEY"), // fxk_…, from Project → Logs Monitoring
//		Host:    "https://fixroom.example.com",
//		Service: "billing",
//	})
//	defer client.Close(context.Background())
//
//	fixroom.Info("order placed", "order.id", 42)
//	fixroom.Error("payment failed", "err", err) // an error among the attributes becomes the exception
//	fixroom.CaptureException(err, "order.id", 42)
//
// The package also has a [log/slog] handler ([NewSlogHandler]), a net/http
// middleware ([Middleware]) and [Recover] for goroutines that may panic.
//
// The wire format and behaviour follow the contract every Fixroom SDK
// shares (proto/sdk.md in the Fixroom repository).
package fixroom
