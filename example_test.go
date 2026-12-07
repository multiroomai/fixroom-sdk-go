package fixroom

// The examples are in package fixroom itself, not fixroom_test: the Fixroom
// host serves this module under its own import path, so no file may import
// the module by name. In your code, every identifier here is fixroom.<Name>.

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"time"
)

func ExampleInit() {
	client := Init(Options{
		Key:     os.Getenv("FIXROOM_KEY"), // fxk_…, from Project → Logs Monitoring
		Host:    "https://fixroom.example.com",
		Service: "billing",
		Release: os.Getenv("GIT_SHA"),
	})
	// Sends what is still queued (at most 2 s) when main returns.
	defer client.Close(context.Background())

	Info("order placed", "order.id", 42)
	if err := chargeCard(); err != nil {
		Error("payment failed", "order.id", 42, "err", err) // err becomes the exception
	}
	SetUser(User{ID: "u_9", Email: "ana@example.com"})
}

func ExampleWith() {
	// Fine before Init: it finds the default client each time it logs.
	log := With("module", "sync")

	log.Warn("slow query", "ms", 1200)
}

func ExampleCaptureException() {
	if err := chargeCard(); err != nil {
		CaptureException(err, "order.id", 42)
	}
}

func ExampleNewSlogHandler() {
	// Logs keep going to stdout, and to Fixroom too.
	slog.SetDefault(slog.New(Tee(
		slog.NewTextHandler(os.Stdout, nil),
		NewSlogHandler(&slog.HandlerOptions{AddSource: true}),
	)))

	slog.Info("order placed", "order.id", 42)
	slog.Error("payment failed", "err", errors.New("card declined"))
}

func ExampleMiddleware() {
	mux := http.NewServeMux()
	mux.HandleFunc("/orders/", func(w http.ResponseWriter, r *http.Request) {
		// Carries this request's request.id, method and path.
		FromContext(r.Context()).Info("loading order")
	})

	server := &http.Server{Addr: ":8080", Handler: Middleware(mux), ReadHeaderTimeout: 10 * time.Second}
	_ = server.ListenAndServe()
}

func ExampleRecover() {
	go func() {
		// Reports a panic as fatal, sends it, then lets it crash the program.
		defer Recover()
		processQueue()
	}()
}

func ExampleClient_Feedback() {
	client := Default()
	result := client.Feedback(context.Background(), Feedback{
		Message: "The invoice page shows the wrong total",
		Email:   "ana@example.com",
	})
	if !result.OK {
		slog.Warn("feedback not sent", "error", result.Error)
	}
}

func chargeCard() error { return nil }

func processQueue() {}
