package claudesources

import (
	"context"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"gokin/internal/securefs"
	"gopkg.in/yaml.v3"
)

type OutputStyle struct {
	Name                   string
	Prompt                 string
	KeepCodingInstructions bool
	ForceForPlugin         bool
}

const (
	maxOutputStyleBytes   = 64 << 10
	maxOutputStyleEntries = 4096
	maxOutputStylesBytes  = 4 << 20
)

// LoadOutputStyles reads regular Markdown files under a single style source.
// Paths walked through the opened root cannot escape the source on reload.
func LoadOutputStyles(ctx context.Context, dir string) []OutputStyle {
	root, err := securefs.OpenCanonicalRoot(dir)
	if err != nil {
		return nil
	}
	defer root.Close()
	var out []OutputStyle
	visited, totalBytes := 0, 0
	_ = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		visited++
		if ctx.Err() != nil || visited > maxOutputStyleEntries || totalBytes >= maxOutputStylesBytes {
			return fs.SkipAll
		}
		if err != nil || !entry.Type().IsRegular() || filepath.Ext(path) != ".md" {
			return nil
		}
		parent, err := root.OpenRoot(filepath.FromSlash(filepath.Dir(path)))
		if err != nil {
			return nil
		}
		defer parent.Close()
		file, err := securefs.OpenRegularAt(parent, filepath.Base(path))
		if err != nil {
			return nil
		}
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, maxOutputStyleBytes+1))
		totalBytes += len(data)
		if err != nil || len(data) > maxOutputStyleBytes || totalBytes > maxOutputStylesBytes ||
			!utf8.Valid(data) || strings.IndexByte(string(data), 0) != -1 {
			return nil
		}
		if style, ok := parseOutputStyle(filepath.Base(path), string(data)); ok {
			out = append(out, style)
		}
		return nil
	})
	return out
}

func parseOutputStyle(filename, document string) (OutputStyle, bool) {
	var metadata struct {
		Name                   string `yaml:"name"`
		KeepCodingInstructions bool   `yaml:"keep-coding-instructions"`
		ForceForPlugin         bool   `yaml:"force-for-plugin"`
	}
	document = strings.TrimPrefix(document, "\ufeff")
	document = strings.ReplaceAll(document, "\r\n", "\n")
	if front, found := strings.CutPrefix(document, "---\n"); found {
		if !strings.HasSuffix(front, "\n") {
			front += "\n"
		}
		header, content, terminated := strings.Cut("\n"+front, "\n---\n")
		if terminated {
			if yaml.Unmarshal([]byte(header), &metadata) != nil {
				metadata.Name, metadata.KeepCodingInstructions, metadata.ForceForPlugin = "", false, false
			}
			document = content
		}
	}
	name := strings.TrimSpace(metadata.Name)
	if name == "" {
		name = strings.TrimSuffix(filename, ".md")
	}
	if name == "" || len(name) > 256 || strings.ContainsAny(name, "\r\n\x00") {
		return OutputStyle{}, false
	}
	return OutputStyle{
		Name: name, Prompt: strings.TrimSpace(document),
		KeepCodingInstructions: metadata.KeepCodingInstructions, ForceForPlugin: metadata.ForceForPlugin,
	}, true
}
