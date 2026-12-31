package format

import (
	"fmt"
	"strings"
	"time"
)

// RelatedFilesHeader separates a file's numbered lines from optional sibling previews.
const RelatedFilesHeader = "\n\n--- Related files in this package ---\n"

// HasDistinctOutput avoids echoing the same diagnostics twice when a
// verifier includes its complete output at the end of the error message.
func HasDistinctOutput(message, output string) bool {
	message, output = strings.TrimSpace(message), strings.TrimSpace(output)
	if output == "" || message == output {
		return false
	}
	prefix, found := strings.CutSuffix(message, output)
	return !found || !strings.HasSuffix(prefix, "\n")
}

// Duration formats a duration in a human-readable way.
func Duration(d time.Duration) string {
	if d < time.Millisecond {
		return "< 1ms"
	}
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	if d < time.Hour {
		minutes := int(d.Minutes())
		seconds := int(d.Seconds()) % 60
		return fmt.Sprintf("%dm %ds", minutes, seconds)
	}
	hours := int(d.Hours())
	minutes := int(d.Minutes()) % 60
	return fmt.Sprintf("%dh %dm", hours, minutes)
}

// Bytes formats a byte size in human-readable format.
func Bytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}
