package fixroom

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"sort"
	"strconv"
	"time"
	"unicode/utf8"
)

// Turning whatever an application logs into plain JSON, at the moment it is
// logged: a value changed after the call must not change the record, and
// nothing a logger is handed (a cycle, a nil pointer with a String method, a
// channel) may panic inside it.

const (
	maxDepth  = 5
	maxKeys   = 50
	maxString = 8192
	// maxDerefs bounds pointer chains, which do not count as depth: a
	// pointer to an interface holding itself would otherwise never end.
	maxDerefs = 8
)

// normalizeAttrs makes an attribute map JSON-safe: at most 50 keys (the
// first in sorted order), each value normalized one level down.
func normalizeAttrs(raw map[string]any) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	keys := sortedKeys(raw)
	if len(keys) > maxKeys {
		keys = keys[:maxKeys]
	}
	out := make(map[string]any, len(keys))
	for _, k := range keys {
		out[k] = normalizeSafe(raw[k], 1)
	}
	return out
}

// normalizeSafe is normalize with a last guard: a value that panics anyway
// becomes its type's name rather than taking the log call down.
func normalizeSafe(v any, depth int) (out any) {
	defer func() {
		if r := recover(); r != nil {
			out = fmt.Sprintf("[%T]", v)
		}
	}()
	return normalize(v, depth, 0)
}

func normalize(v any, depth, derefs int) any {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		return truncate(x)
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, uintptr:
		return x
	case float64:
		return finite(x)
	case float32:
		return finite(float64(x))
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		if f, err := x.Float64(); err == nil {
			return finite(f)
		}
		return truncate(string(x))
	case time.Time:
		return x.Format(time.RFC3339Nano)
	case []byte:
		if utf8.Valid(x) {
			return truncate(string(x))
		}
		return fmt.Sprintf("[%d bytes]", len(x))
	case error:
		// fmt recovers a panicking Error method and prints a nil receiver
		// as <nil>, which a direct x.Error() call would not.
		return truncate(fmt.Sprint(x))
	case slog.Value:
		return normalize(x.Resolve().Any(), depth, derefs+1)
	case slog.LogValuer:
		return normalize(slog.AnyValue(x).Resolve().Any(), depth, derefs+1)
	case []slog.Attr:
		if depth >= maxDepth {
			return "[Object]"
		}
		out := map[string]any{}
		for i, a := range x {
			if i >= maxKeys {
				break
			}
			out[a.Key] = normalize(a.Value, depth+1, 0)
		}
		return out
	case fmt.Stringer:
		return truncate(fmt.Sprint(x))
	case map[string]any:
		if depth >= maxDepth {
			return "[Object]"
		}
		keys := sortedKeys(x)
		if len(keys) > maxKeys {
			keys = keys[:maxKeys]
		}
		out := make(map[string]any, len(keys))
		for _, k := range keys {
			out[k] = normalize(x[k], depth+1, 0)
		}
		return out
	case []any:
		if depth >= maxDepth {
			return "[Array]"
		}
		n := min(len(x), maxKeys)
		out := make([]any, n)
		for i := 0; i < n; i++ {
			out[i] = normalize(x[i], depth+1, 0)
		}
		return out
	}
	return normalizeReflect(reflect.ValueOf(v), depth, derefs)
}

func normalizeReflect(rv reflect.Value, depth, derefs int) any {
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface:
		if rv.IsNil() {
			return nil
		}
		if derefs >= maxDerefs || !rv.Elem().CanInterface() {
			return fmt.Sprintf("[%s]", rv.Type())
		}
		return normalize(rv.Elem().Interface(), depth, derefs+1)
	case reflect.Map:
		if rv.IsNil() {
			return nil
		}
		if depth >= maxDepth {
			return "[Object]"
		}
		type entry struct {
			key   string
			value reflect.Value
		}
		entries := make([]entry, 0, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			entries = append(entries, entry{fmt.Sprint(iter.Key().Interface()), iter.Value()})
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].key < entries[j].key })
		if len(entries) > maxKeys {
			entries = entries[:maxKeys]
		}
		out := make(map[string]any, len(entries))
		for _, e := range entries {
			out[e.key] = normalize(e.value.Interface(), depth+1, 0)
		}
		return out
	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			return nil
		}
		if depth >= maxDepth {
			return "[Array]"
		}
		n := min(rv.Len(), maxKeys)
		out := make([]any, n)
		for i := 0; i < n; i++ {
			out[i] = normalize(rv.Index(i).Interface(), depth+1, 0)
		}
		return out
	case reflect.Struct:
		return viaJSON(rv.Interface(), depth)
	case reflect.String:
		return truncate(rv.String())
	case reflect.Bool:
		return rv.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return rv.Uint()
	case reflect.Float32, reflect.Float64:
		return finite(rv.Float())
	case reflect.Complex64, reflect.Complex128:
		return fmt.Sprint(rv.Complex())
	}
	// Channels, functions, unsafe pointers: the type says enough.
	return fmt.Sprintf("[%s]", rv.Type())
}

// viaJSON turns a struct into the object encoding/json would send, which
// respects json tags and MarshalJSON and leaves out unexported fields.
func viaJSON(v any, depth int) (out any) {
	if depth >= maxDepth {
		return "[Object]"
	}
	defer func() {
		if r := recover(); r != nil {
			out = fmt.Sprintf("[%T]", v)
		}
	}()
	encoded, err := json.Marshal(v)
	if err != nil {
		// A cycle or a field JSON cannot hold (a channel, a function).
		return fmt.Sprintf("[%T]", v)
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	var decoded any
	if decoder.Decode(&decoded) != nil {
		return fmt.Sprintf("[%T]", v)
	}
	return normalize(decoded, depth, 0)
}

// truncate caps a string at maxString characters (runes).
func truncate(s string) string {
	if len(s) <= maxString {
		return s
	}
	count := 0
	for i := range s {
		if count == maxString {
			return s[:i] + "…"
		}
		count++
	}
	return s
}

// finite keeps a float, or names NaN and the infinities, which JSON cannot hold.
func finite(f float64) any {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return strconv.FormatFloat(f, 'g', -1, 64)
	}
	return f
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// merge layers attribute maps, later ones winning. It never changes its
// inputs and returns nil when there is nothing.
func merge(layers ...map[string]any) map[string]any {
	size := 0
	for _, layer := range layers {
		size += len(layer)
	}
	if size == 0 {
		return nil
	}
	out := make(map[string]any, size)
	for _, layer := range layers {
		for k, v := range layer {
			out[k] = v
		}
	}
	return out
}
