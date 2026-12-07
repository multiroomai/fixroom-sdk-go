package fixroom

import (
	"fmt"
	"reflect"
	"runtime/debug"
	"strings"
	"sync"
	"time"
)

// pkgPrefix is this package's import path plus a dot, read at run time
// because the Fixroom host serves the module under its own address.
var pkgPrefix = reflect.TypeOf((*Client)(nil)).Elem().PkgPath() + "."

const maxCauses = 10

// exceptionOf describes an error: its concrete type, its message, and the
// stack plus the chain of wrapped errors.
func exceptionOf(err error, stack string) *Exception {
	exc := &Exception{Type: typeName(err), Message: truncate(fmt.Sprint(err)), Stacktrace: stack}
	if causes := causeLines(err); len(causes) > 0 {
		exc.Stacktrace = strings.TrimRight(stack, "\n") + "\n" + strings.Join(causes, "\n")
	}
	return exc
}

// panicException describes a recovered panic value: an error as an error,
// anything else as type "panic" with the value printed.
func panicException(v any, stack string) *Exception {
	if err, ok := v.(error); ok {
		return exceptionOf(err, stack)
	}
	return &Exception{Type: "panic", Message: truncate(fmt.Sprint(v)), Stacktrace: stack}
}

func typeName(v any) string { return fmt.Sprintf("%T", v) }

func exceptionMessage(exc *Exception) string {
	if exc.Message == "" {
		return exc.Type
	}
	return exc.Type + ": " + exc.Message
}

// causeLines renders the errors.Unwrap chain (and errors.Join branches) as
// "Caused by: <type>: <message>", the way the other SDKs append causes.
func causeLines(err error) (lines []string) {
	defer func() {
		// An Unwrap method on a nil receiver may panic; keep what was found.
		_ = recover()
	}()
	var walk func(error, int)
	walk = func(e error, depth int) {
		for _, cause := range unwrap(e) {
			if len(lines) >= maxCauses || depth > maxCauses {
				return
			}
			lines = append(lines, "Caused by: "+typeName(cause)+": "+truncate(fmt.Sprint(cause)))
			walk(cause, depth+1)
		}
	}
	walk(err, 0)
	return lines
}

func unwrap(err error) []error {
	switch x := err.(type) {
	case interface{ Unwrap() error }:
		if inner := x.Unwrap(); inner != nil {
			return []error{inner}
		}
	case interface{ Unwrap() []error }:
		return x.Unwrap()
	}
	return nil
}

// callerStack is the current goroutine's stack in Go's own format, without
// the SDK's (and log/slog's) frames on top, so it starts where the
// application logged.
func callerStack() string {
	return trimStack(string(debug.Stack()))
}

func trimStack(stack string) string {
	lines := strings.Split(strings.TrimRight(stack, "\n"), "\n")
	if len(lines) < 3 {
		return stack
	}
	// lines[0] is "goroutine N [running]:"; then a function line and a file
	// line per frame.
	i := 1
	for i+1 < len(lines) && internalFrame(lines[i]) {
		i += 2
	}
	return lines[0] + "\n" + strings.Join(lines[i:], "\n")
}

func internalFrame(function string) bool {
	return strings.HasPrefix(function, "runtime/debug.") ||
		strings.HasPrefix(function, pkgPrefix) ||
		strings.HasPrefix(function, "log/slog.")
}

// topFrame is the first application frame of a stack, as "function
// file:line", without the argument words and pc offset that change from
// call to call. The panic machinery is skipped, or every panic would look
// alike.
func topFrame(stack string) string {
	lines := strings.Split(stack, "\n")
	for i := 0; i+1 < len(lines); i++ {
		function := lines[i]
		if function == "" || strings.HasPrefix(function, "\t") || strings.HasPrefix(function, "goroutine ") ||
			strings.HasPrefix(function, "Caused by:") || strings.HasPrefix(function, "panic(") ||
			strings.HasPrefix(function, "runtime.") || !strings.HasPrefix(lines[i+1], "\t") {
			continue
		}
		file := strings.TrimSpace(lines[i+1])
		if j := strings.LastIndex(function, "("); j > 0 {
			function = function[:j]
		}
		if j := strings.Index(file, " +0x"); j >= 0 {
			file = file[:j]
		}
		return function + " " + file
	}
	return ""
}

// fingerprint is what makes two errors "the same" for dedupe: level, type,
// message and the top stack frame.
func fingerprint(rec *Record) string {
	excType, frame := "", ""
	if rec.Exception != nil {
		excType, frame = rec.Exception.Type, topFrame(rec.Exception.Stacktrace)
	}
	return string(rec.Level) + "\x00" + excType + "\x00" + rec.Message + "\x00" + frame
}

// The same error value is reported once, however many layers capture it.
// In Go each layer usually wraps the error on its way up, so a capture is
// skipped when the error or anything it wraps was captured moments ago.
// Only pointer errors have an identity to compare. Sentinels such as io.EOF
// are pointers too and recur legitimately, which is why the memory lasts
// seconds, not forever; dedupe counts real repeats.
const (
	reportedTTL = 5 * time.Second
	reportedMax = 1024
)

var reported = struct {
	sync.Mutex
	seen  map[error]time.Time
	order []error
}{seen: map[error]time.Time{}}

func isPointer(err error) bool {
	t := reflect.TypeOf(err)
	return t != nil && t.Kind() == reflect.Pointer
}

func alreadyReported(err error) bool {
	reported.Lock()
	defer reported.Unlock()
	if len(reported.seen) == 0 {
		return false
	}
	now := time.Now()
	found := false
	visited := 0
	var walk func(error)
	walk = func(e error) {
		if found || visited > 32 || e == nil {
			return
		}
		visited++
		if isPointer(e) {
			if at, ok := reported.seen[e]; ok && now.Sub(at) < reportedTTL {
				found = true
				return
			}
		}
		for _, cause := range unwrap(e) {
			walk(cause)
		}
	}
	func() {
		defer func() { _ = recover() }()
		walk(err)
	}()
	return found
}

func markReported(err error) {
	if !isPointer(err) {
		return
	}
	reported.Lock()
	defer reported.Unlock()
	now := time.Now()
	if _, ok := reported.seen[err]; !ok {
		reported.order = append(reported.order, err)
	}
	reported.seen[err] = now
	// Forget the expired, and the oldest past the cap.
	for len(reported.order) > 0 {
		oldest := reported.order[0]
		if len(reported.order) <= reportedMax && now.Sub(reported.seen[oldest]) < reportedTTL {
			break
		}
		delete(reported.seen, oldest)
		reported.order = reported.order[1:]
	}
}
