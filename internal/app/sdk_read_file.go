package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"unicode/utf8"

	"gokin/internal/securefs"
	"gokin/internal/security"

	"golang.org/x/text/encoding/unicode"
)

const (
	sdkDefaultReadBytes = 1 << 20
	sdkMaxReadBytes     = 10 << 20
)

func (a *App) readSDKFile(ctx context.Context, data json.RawMessage) (map[string]any, error) {
	var request struct {
		Path     string  `json:"path"`
		MaxBytes float64 `json:"max_bytes"`
		Encoding string  `json:"encoding"`
	}
	if err := json.Unmarshal(data, &request); err != nil {
		return nil, fmt.Errorf("invalid read_file request")
	}
	if request.Path == "" {
		return nil, fmt.Errorf("read_file requires a path")
	}
	limit := int64(sdkDefaultReadBytes)
	if request.MaxBytes > 0 {
		limit = int64(min(request.MaxBytes, sdkMaxReadBytes))
	}

	a.ensureSDKRootBaseline()
	a.mu.Lock()
	workDir, manager := a.workDir, a.permManager
	if a.config == nil {
		a.mu.Unlock()
		return nil, fmt.Errorf("file unavailable to this session")
	}
	exceptions := append([]string(nil), a.config.Tools.AllowSecretPaths...)
	a.mu.Unlock()
	a.grantedDirsMu.Lock()
	dirs := append([]sdkRootDirectory(nil), a.sdkRootBaseline...)
	for _, dir := range a.grantedDirs {
		dirs = append(dirs, sdkRootDirectory{path: dir, canonical: dir})
	}
	a.grantedDirsMu.Unlock()

	path := request.Path
	if !filepath.IsAbs(path) {
		path = filepath.Join(workDir, path)
	}
	path = filepath.Clean(path)
	unavailable := fmt.Errorf("file unavailable to this session")
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, unavailable
	}
	if !manager.AllowsDirectHostRead(ctx, workDir, path) ||
		(path != resolved && !manager.AllowsDirectHostRead(ctx, workDir, resolved)) {
		return nil, unavailable
	}
	validator := security.NewPathValidator(nil, true)
	validator.SetAllowSecretPaths(exceptions)
	if validator.IsSecretPath(path) || validator.IsSecretPath(resolved) {
		return nil, unavailable
	}
	var root, relative string
	requestedInScope := sdkPathRelativeTo(workDir, path) != ""
	for _, dir := range dirs {
		requestedInScope = requestedInScope || sdkPathRelativeTo(dir.canonical, path) != "" ||
			sdkPathRelativeTo(dir.path, path) != ""
		if rel := sdkPathRelativeTo(dir.canonical, resolved); root == "" && rel != "" {
			root, relative = dir.canonical, rel
		}
	}
	if root == "" || !requestedInScope || !a.isDirAccessAllowed(resolved) {
		return nil, unavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, err := securefs.OpenRootRegularRead(root, relative)
	if err != nil {
		return nil, unavailable
	}
	defer file.Close()
	contents, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || !a.isDirAccessAllowed(resolved) ||
		!manager.AllowsDirectHostRead(ctx, workDir, path) ||
		(path != resolved && !manager.AllowsDirectHostRead(ctx, workDir, resolved)) {
		return nil, unavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := map[string]any{"absPath": path, "requested_path": request.Path}
	if int64(len(contents)) > limit {
		contents = contents[:limit]
		result["truncated"] = true
	}
	if request.Encoding == "base64" {
		result["contents"] = base64.StdEncoding.EncodeToString(contents)
		result["encoding"] = "base64"
	} else {
		lossy := !utf8.Valid(contents)
		if lossy {
			contents, err = unicode.UTF8.NewDecoder().Bytes(contents)
			if err != nil {
				return nil, unavailable
			}
		}
		result["contents"], result["lossy"] = string(contents), lossy
	}
	return result, nil
}

func sdkPathRelativeTo(dir, path string) string {
	relative, err := filepath.Rel(dir, path)
	if err == nil && filepath.IsLocal(relative) && relative != "." {
		return relative
	}
	return ""
}
