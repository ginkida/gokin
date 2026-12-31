package format

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
)

func TestModelRowPreservesIDAndWrapsUnicodeDetails(t *testing.T) {
	const id, details = "k3.1-pro", "Plus 256K · 推理模式 · модель"
	if got := ModelRow(id, "", 5); got != id {
		t.Fatalf("ID changed: %q", got)
	}
	if got := ModelRow(id, details, 80); got != id+strings.Repeat(" ", 18)+details {
		t.Fatalf("unexpected wide layout: %q", got)
	}
	got := ModelRow(id, details, 15)
	if !strings.HasPrefix(got, id+"\n  ") || strings.Join(strings.Fields(got), " ") != id+" "+details {
		t.Fatalf("lost model details: %q", got)
	}
	for _, line := range strings.Split(got, "\n") {
		if ansi.StringWidth(line) > 15 {
			t.Fatalf("row overflow: %q", line)
		}
	}
}

func TestHasDistinctOutputRequiresAnEntireDuplicate(t *testing.T) {
	for _, test := range []struct {
		message, output string
		distinct        bool
	}{
		{"compile failed:\nSyntaxError\n", "SyntaxError", false},
		{"exit 1", "exit 1", false},
		{"exit 1", "", false},
		{"exit 1", "1", true},
		{"exit 1", "AssertionError: 5 != 0", true},
	} {
		if HasDistinctOutput(test.message, test.output) != test.distinct {
			t.Errorf("incorrect output detection for %+v", test)
		}
	}
}

func TestDuration(t *testing.T) {
	tests := []struct {
		d    time.Duration
		want string
	}{
		{0, "< 1ms"},
		{500 * time.Microsecond, "< 1ms"},
		{1 * time.Millisecond, "1ms"},
		{50 * time.Millisecond, "50ms"},
		{999 * time.Millisecond, "999ms"},
		{1 * time.Second, "1.0s"},
		{1500 * time.Millisecond, "1.5s"},
		{59*time.Second + 900*time.Millisecond, "59.9s"},
		{1 * time.Minute, "1m 0s"},
		{2*time.Minute + 30*time.Second, "2m 30s"},
		{59*time.Minute + 59*time.Second, "59m 59s"},
		{1 * time.Hour, "1h 0m"},
		{2*time.Hour + 15*time.Minute, "2h 15m"},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			got := Duration(tt.d)
			if got != tt.want {
				t.Errorf("Duration(%v) = %q, want %q", tt.d, got, tt.want)
			}
		})
	}
}

func TestBytes(t *testing.T) {
	tests := []struct {
		b    int64
		want string
	}{
		{0, "0 B"},
		{1, "1 B"},
		{1023, "1023 B"},
		{1024, "1.0 KB"},
		{1536, "1.5 KB"},
		{1048576, "1.0 MB"},
		{1073741824, "1.0 GB"},
		{1099511627776, "1.0 TB"},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			got := Bytes(tt.b)
			if got != tt.want {
				t.Errorf("Bytes(%d) = %q, want %q", tt.b, got, tt.want)
			}
		})
	}
}
