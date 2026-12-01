package update

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// release.yml archives the build output under its target name
// (`tar -czvf gokin-linux-amd64.tar.gz gokin-linux-amd64`). The extraction
// fixtures all used a bare "gokin" entry, so the published layout was never
// exercised and every real install ended in "binary not found in archive".
func writeReleaseTarGz(t *testing.T, path, entry string, content []byte) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gzw := gzip.NewWriter(f)
	tw := tar.NewWriter(gzw)
	if err := tw.WriteHeader(&tar.Header{Name: entry, Mode: 0o755, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestExtractBinaryAcceptsPublishedReleaseLayout(t *testing.T) {
	target := "gokin-" + runtime.GOOS + "-" + runtime.GOARCH
	content := []byte("release binary")

	t.Run("tar.gz", func(t *testing.T) {
		dir := t.TempDir()
		archive := filepath.Join(dir, target+".tar.gz")
		writeReleaseTarGz(t, archive, target, content)
		out, err := NewDownloader(DefaultConfig(), dir).ExtractBinary(archive, "gokin")
		if err != nil {
			t.Fatalf("published tar.gz layout rejected: %v", err)
		}
		if data, _ := os.ReadFile(out); string(data) != string(content) {
			t.Fatalf("extracted %q", data)
		}
	})

	t.Run("zip", func(t *testing.T) {
		dir := t.TempDir()
		archive := filepath.Join(dir, target+".zip")
		f, err := os.Create(archive)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(f)
		w, err := zw.Create(target + ".exe")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		out, err := NewDownloader(DefaultConfig(), dir).ExtractBinary(archive, "gokin")
		if err != nil {
			t.Fatalf("published zip layout rejected: %v", err)
		}
		if data, _ := os.ReadFile(out); string(data) != string(content) {
			t.Fatalf("extracted %q", data)
		}
	})

	t.Run("other platform is not installed", func(t *testing.T) {
		dir := t.TempDir()
		archive := filepath.Join(dir, "other.tar.gz")
		writeReleaseTarGz(t, archive, "gokin-plan9-mips", content)
		if out, err := NewDownloader(DefaultConfig(), dir).ExtractBinary(archive, "gokin"); err == nil {
			t.Fatalf("extracted a binary built for another platform: %s", out)
		}
	})
}
