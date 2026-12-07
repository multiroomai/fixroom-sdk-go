package fixroom

import (
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"strings"
	"testing"
	"time"
)

type point struct {
	X      int       `json:"x"`
	Y      int       `json:"y"`
	At     time.Time `json:"at"`
	secret string
}

type node struct {
	Name string `json:"name"`
	Next *node  `json:"next,omitempty"`
}

type nilStringer struct{ name string }

func (n *nilStringer) String() string { return n.name } // panics on a nil receiver

type status int

func TestNormalize(t *testing.T) {
	when := time.Date(2026, 10, 12, 9, 30, 0, 123, time.UTC)
	var stringer *nilStringer
	cycle := &node{Name: "a"}
	cycle.Next = cycle
	self := map[string]any{}
	self["self"] = self
	var loop any
	loop = &loop

	got := normalizeAttrs(map[string]any{
		"string":   "s",
		"int":      7,
		"float":    1.5,
		"nan":      math.NaN(),
		"inf":      math.Inf(1),
		"bool":     true,
		"nil":      nil,
		"time":     when,
		"duration": 1500 * time.Millisecond,
		"error":    errors.New("boom"),
		"stringer": stringer,
		"struct":   point{X: 1, Y: 2, At: when, secret: "no"},
		"pointer":  &point{X: 3},
		"cycle":    cycle,
		"selfmap":  self,
		"loop":     loop,
		"named":    status(3),
		"intmap":   map[int]string{2: "b", 1: "a"},
		"slice":    []int{1, 2, 3},
		"bytes":    []byte("text"),
		"chan":     make(chan int),
		"func":     func() {},
		"slog":     slog.IntValue(5),
	})
	want := map[string]any{
		"string": "s", "int": 7, "float": 1.5, "nan": "NaN", "inf": "+Inf", "bool": true, "nil": nil,
		"time": "2026-10-12T09:30:00.000000123Z", "duration": "1.5s", "error": "boom", "stringer": "<nil>",
		"named": int64(3), "bytes": "text", "chan": "[chan int]", "func": "[func()]", "slog": int64(5),
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %#v, want %#v", k, got[k], v)
		}
	}
	if s := got["struct"].(map[string]any); s["x"] != int64(1) || s["at"] != "2026-10-12T09:30:00.000000123Z" || s["secret"] != nil {
		t.Errorf("struct %#v", s)
	}
	if p := got["pointer"].(map[string]any); p["x"] != int64(3) {
		t.Errorf("pointer %#v", p)
	}
	if got["cycle"] != "[fixroom.node]" {
		t.Errorf("cycle %#v", got["cycle"])
	}
	if m := got["intmap"].(map[string]any); m["1"] != "a" || m["2"] != "b" {
		t.Errorf("intmap %#v", m)
	}
	if s := got["slice"].([]any); len(s) != 3 || s[2] != 3 {
		t.Errorf("slice %#v", s)
	}
	if _, err := json.Marshal(got); err != nil {
		t.Errorf("normalized attributes do not encode: %v", err)
	}
	// The self-referencing map stops at the depth limit.
	depth := 0
	for value := got["selfmap"]; ; depth++ {
		m, ok := value.(map[string]any)
		if !ok {
			if value != "[Object]" {
				t.Errorf("deepest value %#v", value)
			}
			break
		}
		value = m["self"]
	}
	if depth != maxDepth-1 {
		t.Errorf("nesting %d levels, want %d", depth, maxDepth-1)
	}
	if !strings.HasPrefix(got["loop"].(string), "[") {
		t.Errorf("loop %#v", got["loop"])
	}
}

func TestNormalizeCaps(t *testing.T) {
	long := strings.Repeat("é", maxString+10)
	many := map[string]any{}
	for i := 0; i < 80; i++ {
		many[string(rune('A'+i))] = i
	}
	list := make([]int, 80)
	got := normalizeAttrs(map[string]any{"long": long, "many": many, "list": list})
	if s := got["long"].(string); len([]rune(s)) != maxString+1 || !strings.HasSuffix(s, "…") {
		t.Errorf("string of %d runes", len([]rune(s)))
	}
	if m := got["many"].(map[string]any); len(m) != maxKeys {
		t.Errorf("%d keys", len(m))
	}
	if l := got["list"].([]any); len(l) != maxKeys {
		t.Errorf("%d items", len(l))
	}
	top := map[string]any{}
	for i := 0; i < 80; i++ {
		top[string(rune('A'+i))] = i
	}
	if n := len(normalizeAttrs(top)); n != maxKeys {
		t.Errorf("%d top-level keys", n)
	}
}

func TestParseArgs(t *testing.T) {
	err := errors.New("x")
	raw, first := parseArgs([]any{
		"a", 1,
		slog.Group("http", slog.Int("status", 200), slog.Group("req", slog.String("id", "r1"))),
		slog.String("b", "2"),
		map[string]any{"c": 3},
		err,
		42,
		"dangling",
	})
	if first != err {
		t.Errorf("first error %v", first)
	}
	want := map[string]any{"a": 1, "http.status": int64(200), "http.req.id": "r1", "b": "2", "c": 3, "error": err, badKey: "dangling"}
	for k, v := range want {
		if raw[k] != v {
			t.Errorf("%s = %#v, want %#v", k, raw[k], v)
		}
	}
}

func TestTopFrame(t *testing.T) {
	stack := "goroutine 7 [running]:\n" +
		"panic({0x1, 0x2})\n\t/usr/local/go/src/runtime/panic.go:787 +0x124\n" +
		"runtime.panicmem(...)\n\t/usr/local/go/src/runtime/panic.go:262\n" +
		"main.(*Worker).run(0x14000123000, {0x1, 0x2})\n\t/app/worker.go:42 +0x1d\n" +
		"main.main()\n\t/app/main.go:10 +0x20\n"
	if got := topFrame(stack); got != "main.(*Worker).run /app/worker.go:42" {
		t.Errorf("top frame %q", got)
	}
}
