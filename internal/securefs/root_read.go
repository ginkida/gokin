package securefs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// OpenRootRegularRead opens a canonical path below a canonical directory.
// Each opened directory is verified against its non-symlink entry before
// descent, so a replacement cannot redirect a path-based policy decision.
func OpenRootRegularRead(directory, relative string) (*os.File, error) {
	if !filepath.IsLocal(relative) || filepath.Clean(relative) != relative || relative == "." {
		return nil, fmt.Errorf("expected a local file path")
	}
	root, err := OpenCanonicalRoot(filepath.Join(directory, filepath.Dir(relative)))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return OpenRegularAt(root, filepath.Base(relative))
}

// OpenCanonicalRoot pins a directory without following symlink entries.
func OpenCanonicalRoot(directory string) (*os.Root, error) {
	volume := filepath.VolumeName(directory) + string(filepath.Separator)
	dirRelative, err := filepath.Rel(volume, directory)
	if err != nil || !filepath.IsLocal(dirRelative) {
		return nil, fmt.Errorf("expected a canonical absolute directory")
	}
	root, err := os.OpenRoot(volume)
	if err != nil {
		return nil, err
	}
	if dirRelative == "." {
		return root, nil
	}
	for _, component := range strings.Split(dirRelative, string(filepath.Separator)) {
		expected, err := root.Lstat(component)
		if err != nil || !expected.IsDir() {
			root.Close()
			return nil, fmt.Errorf("read directory entry unavailable")
		}
		next, err := root.OpenRoot(component)
		_ = root.Close()
		if err != nil {
			return nil, err
		}
		root = next
		if opened, err := root.Stat("."); err != nil || !os.SameFile(expected, opened) {
			root.Close()
			return nil, fmt.Errorf("read directory entry changed while opening")
		}
	}
	return root, nil
}

// OpenRegularAt opens a single regular file without following symlinks.
func OpenRegularAt(root *os.Root, name string) (*os.File, error) {
	if name == "." || !filepath.IsLocal(name) || filepath.Base(name) != name {
		return nil, fmt.Errorf("expected a local filename")
	}
	before, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, fmt.Errorf("read file entry unavailable")
	}
	file, err := root.OpenFile(name, rootReadFlags, 0)
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(before, opened) {
		_ = file.Close()
		return nil, fmt.Errorf("read file entry changed while opening")
	}
	return file, nil
}
