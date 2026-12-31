package tools

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gokin/internal/fileutil"
	"gokin/internal/security"
)

// AutomaticReader reads files that go into the conversation without a call
// naming them: previews of neighbours, tested sources, predicted files. The
// repository chooses those names, so a link or a credential-like file is
// skipped here and stays available to an explicit read.
type AutomaticReader struct {
	workDir string
	grants  func() []string        // directories added to the workspace, if any
	allows  func(path string) bool // the user's Read policy, if any
}

func NewAutomaticReader(workDir string, grants func() []string, allows func(path string) bool) *AutomaticReader {
	return &AutomaticReader{workDir: workDir, grants: grants, allows: allows}
}

// AllowedDirs returns the directories the user has granted so far.
func (t *ReadTool) AllowedDirs() []string {
	if t.pathValidator == nil {
		return nil
	}
	return t.pathValidator.AllowedDirs()
}

// Read returns at most maxBytes from the start of a permitted regular file.
func (r *AutomaticReader) Read(path string, maxBytes int64) ([]byte, bool) {
	// The workspace itself may be reached through a link (/var on macOS); only
	// what lies below it has to be link-free.
	if rel, err := filepath.Rel(r.workDir, path); err == nil && filepath.IsLocal(rel) {
		path = rel
	}
	dirs := []string{r.workDir}
	if r.grants != nil {
		dirs = append(dirs, r.grants()...)
	}
	validator := security.NewWorkspacePathValidator(r.workDir, dirs, false)
	resolved, err := validator.ValidateFile(path)
	if err != nil || credentialContent(resolved, validator) || r.allows != nil && !r.allows(resolved) {
		return nil, false
	}
	file, err := fileutil.OpenRegularRead(resolved)
	if err != nil {
		return nil, false
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxBytes))
	return data, err == nil
}

// FilePredictor predicts related files based on access patterns and import graphs.
// Implemented by ContextPredictor via an adapter to avoid import cycles.
type FilePredictor interface {
	PredictFiles(currentFile string, limit int) []PredictedFile
}

// PredictedFile represents a predicted related file.
type PredictedFile struct {
	Path       string
	Confidence float64
	Reason     string
}

// ContextEnricher appends relevant project context to tool results
// after a write/edit, so the model can spot inconsistencies immediately.
type ContextEnricher struct {
	workDir   string
	reader    *AutomaticReader
	predictor FilePredictor
}

// Source files longer than this are only looked at up to the limit.
const enrichmentReadBytes = 1 << 20

// NewContextEnricher creates a new enricher for the given project root.
func NewContextEnricher(workDir string) *ContextEnricher {
	return &ContextEnricher{workDir: workDir, reader: NewAutomaticReader(workDir, nil, nil)}
}

// SetReader installs the reader that knows the user's grants and Read policy.
func (e *ContextEnricher) SetReader(r *AutomaticReader) {
	e.reader = r
}

// SetPredictor sets the file predictor for prediction-based enrichment.
func (e *ContextEnricher) SetPredictor(p FilePredictor) {
	e.predictor = p
}

// Enrich returns a context hint for the given file path, or empty string if not applicable.
func (e *ContextEnricher) Enrich(filePath string) string {
	var result string
	switch {
	case isGitHubWorkflow(filePath):
		result = e.enrichWorkflow(filePath)
	case strings.HasSuffix(filePath, "_test.go"):
		result = e.enrichTestFile(filePath)
	}

	// Append prediction-based context for any file type
	if prediction := e.enrichFromPredictions(filePath); prediction != "" {
		if result != "" {
			result += "\n" + prediction
		} else {
			result = prediction
		}
	}
	return result
}

// enrichFromPredictions uses the file predictor to find related files
// and include brief summaries of high-confidence predictions.
func (e *ContextEnricher) enrichFromPredictions(filePath string) string {
	if e.predictor == nil {
		return ""
	}
	predictions := e.predictor.PredictFiles(filePath, 3)
	if len(predictions) == 0 {
		return ""
	}

	var hints []string
	for _, p := range predictions {
		if p.Confidence < 0.3 {
			continue
		}
		summary := e.readFileSummary(p.Path, 3)
		if summary != "" {
			hints = append(hints, fmt.Sprintf("%s (%s): %s",
				filepath.Base(p.Path), p.Reason, summary))
		}
	}
	if len(hints) == 0 {
		return ""
	}
	return "[context:predicted] Related files: " + strings.Join(hints, "; ")
}

// readFileSummary reads the first N non-empty, non-comment lines from a file.
func (e *ContextEnricher) readFileSummary(path string, lines int) string {
	data, ok := e.reader.Read(path, enrichmentReadBytes)
	if !ok {
		return ""
	}

	var result []string
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for len(result) < lines && scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" && !strings.HasPrefix(line, "//") && !strings.HasPrefix(line, "#") {
			result = append(result, line)
		}
	}
	return strings.Join(result, " | ")
}

// enrichWorkflow adds canonical version info from go.mod and other workflow files.
func (e *ContextEnricher) enrichWorkflow(filePath string) string {
	var hints []string

	if _, ok := e.reader.Read(filepath.Join(e.workDir, "go.mod"), enrichmentReadBytes); ok {
		if ver := readGoModVersion(e.workDir); ver != "" {
			hints = append(hints, fmt.Sprintf("go.mod specifies go %s", ver))
		}
	}

	baseName := filepath.Base(filePath)
	workflowDir := filepath.Join(e.workDir, ".github", "workflows")
	entries, err := os.ReadDir(workflowDir)
	if err != nil {
		return formatHints(hints)
	}

	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || name == baseName {
			continue
		}
		if !strings.HasSuffix(name, ".yml") && !strings.HasSuffix(name, ".yaml") {
			continue
		}
		data, ok := e.reader.Read(filepath.Join(workflowDir, name), enrichmentReadBytes)
		if !ok {
			continue
		}
		if m := goVersionInWorkflowRe.FindStringSubmatch(string(data)); m != nil {
			hints = append(hints, fmt.Sprintf("%s uses go-version: %s", name, m[1]))
		}
	}

	return formatHints(hints)
}

var exportedFuncRe = regexp.MustCompile(`^func\s+([A-Z]\w*)\s*\(([^)]*)\)`)

// enrichTestFile adds exported function signatures from the source file being tested.
func (e *ContextEnricher) enrichTestFile(testPath string) string {
	srcPath := strings.TrimSuffix(testPath, "_test.go") + ".go"
	data, ok := e.reader.Read(srcPath, enrichmentReadBytes)
	if !ok {
		return ""
	}

	var sigs []string
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := scanner.Text()
		if m := exportedFuncRe.FindStringSubmatch(line); m != nil {
			sigs = append(sigs, fmt.Sprintf("func %s(%s)", m[1], m[2]))
		}
	}

	if len(sigs) == 0 {
		return ""
	}

	result := "[context] Tested file signatures: " + strings.Join(sigs, ", ")
	if runes := []rune(result); len(runes) > 500 {
		result = string(runes[:497]) + "..."
	}
	return result
}

func formatHints(hints []string) string {
	if len(hints) == 0 {
		return ""
	}
	return "[context] " + strings.Join(hints, "; ")
}
