package logging

import (
	"strings"
	"testing"
)

func TestNop_DoesNotPanic(t *testing.T) {
	Nop("anything %d %s", 1, "two")
}

func TestOrNop_ReturnsProvidedLogger(t *testing.T) {
	var got string
	logf := OrNop(func(format string, args ...any) { got = format })
	logf("hello")

	if got != "hello" {
		t.Fatalf("expected the supplied logger to be used, got %q", got)
	}
}

func TestOrNop_SubstitutesNop(t *testing.T) {
	logf := OrNop(nil)
	if logf == nil {
		t.Fatal("OrNop(nil) must return a usable logger")
	}
	logf("must not panic %v", 1)
}

func TestNotable(t *testing.T) {
	tests := []struct {
		name   string
		format string
		args   []any
		want   string
	}{
		{name: "warning keeps its text", format: "[yellow]commit search failed: %v[-]", args: []any{"503"}, want: "commit search failed: 503\n"},
		{name: "error keeps its text", format: "[red]fetch %s failed[-]", args: []any{"mona"}, want: "fetch mona failed\n"},
		{name: "diagnostic detail is dropped", format: "[gray]rest base=%s[-]", args: []any{"x"}, want: ""},
		{name: "unmarked text is kept", format: "plain %d", args: []any{1}, want: "plain 1\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var b strings.Builder
			Notable(&b)(tc.format, tc.args...)
			if got := b.String(); got != tc.want {
				t.Errorf("Notable(%q) wrote %q, want %q", tc.format, got, tc.want)
			}
		})
	}
}
