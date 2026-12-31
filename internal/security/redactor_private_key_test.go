package security

import (
	"fmt"
	"strings"
	"testing"
)

// pemLine builds a boundary line at run time: secret scanners flag it when it
// is spelled out in a source file, even around synthetic data.
func pemLine(edge, kind string) string {
	return strings.Repeat("-", 5) + edge + " " + kind + "PRIVATE" + " KEY" + strings.Repeat("-", 5)
}

func syntheticKeyLines(count int) []string {
	lines := make([]string, count)
	for i := range lines {
		lines[i] = fmt.Sprintf("SYNTHETICkeyLINE%03d", i) + strings.Repeat("aB3+/x", 7) + "Zz"
	}
	return lines
}

func TestRedactPrivateKeyCutBeforeItsEnd(t *testing.T) {
	body := syntheticKeyLines(4)
	plain := pemLine("BEGIN", "")
	lines := append([]string{plain}, body...)
	number := func(format string) string {
		var out []string
		for i, line := range lines {
			out = append(out, fmt.Sprintf(format, i+1, line))
		}
		return strings.Join(out, "\n")
	}
	for name, text := range map[string]string{
		"pkcs8":        strings.Join(lines, "\n"),
		"openssh":      pemLine("BEGIN", "OPENSSH ") + "\n" + strings.Join(body, "\n"),
		"crlf":         strings.Join(lines, "\r\n"),
		"encrypted":    pemLine("BEGIN", "RSA ") + "\nProc-Type: 4,ENCRYPTED\nDEK-Info: AES-128-CBC,00FF\n\n" + strings.Join(body, "\n"),
		"json":         strings.Join(lines, `\n`),
		"read":         number("%6d\t%s"),
		"grep":         number("deploy/notes.txt:%d: %s"),
		"diff":         "+" + strings.Join(lines, "\n+"),
		"removed":      "-" + strings.Join(lines, "\n-"),
		"yaml":         "  " + strings.Join(lines, "\n  "),
		"last partial": strings.Join(lines, "\n") + "\nSYNTH",
		"with a note":  strings.Join(lines, "\n") + "\n... (truncated)",
		"complete":     strings.Join(lines, "\n") + "\nSYNTH==\n" + pemLine("END", ""),
	} {
		redactor := NewSecretRedactor()
		got := redactor.Redact("before\n" + text + "\nafter it")
		if strings.Contains(got, "SYNTH") || strings.Contains(got, "PRIVATE KEY") {
			t.Errorf("%s: key material left: %q", name, got)
		}
		if !strings.HasPrefix(got, "before\n") || !strings.HasSuffix(got, "\nafter it") {
			t.Errorf("%s: surrounding text changed: %q", name, got)
		}
		if again := redactor.Redact(got); again != got {
			t.Errorf("%s: not idempotent: %q", name, again)
		}
	}
}

// The redactor also runs on read output: code that names the header must keep
// every line around it.
func TestRedactPrivateKeyHeaderInSourceKeepsTheCode(t *testing.T) {
	header := pemLine("BEGIN", "")
	for _, after := range []string{
		"\") {\n\t\treturn validatePrivateKeyMaterialFromDisk(block)\n\t}",
		"\\n\" +\n\tvalidatePrivateKeyMaterialFromDisk(block)",
		"`,\n\tvalidatePrivateKeyMaterialFromDisk,",
		"\nshould start the file, followed by base64 text.",
		"\n<base64EncodedPrivateKeyMaterial>\n",
	} {
		source := "\tif strings.Contains(text, \"" + header + after
		want := strings.Replace(source, header, "[REDACTED]", 1)
		if got := NewSecretRedactor().Redact(source); got != want {
			t.Errorf("source changed:\n got %q\nwant %q", got, want)
		}
	}
}
