package ssh

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pkg/sftp"
)

func TestSFTPDownloadPublishesOnlyCompleteFile(t *testing.T) {
	handlers := sftp.InMemHandler()
	faults := &interruptedSFTPReader{FileReader: handlers.FileGet}
	handlers.FileGet = faults
	client := newInMemorySFTPClient(t, handlers)

	content := bytes.Repeat([]byte("fixture data\n"), 9000)
	for _, path := range []string{"/interrupted", "/truncated", "/complete"} {
		file, err := client.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write(content); err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}

	dir := t.TempDir()
	target := filepath.Join(dir, "output.txt")
	if err := os.WriteFile(target, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	assertFiles := func(want []byte) {
		t.Helper()
		got, err := os.ReadFile(target)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("destination size = %d, want %d, read error = %v", len(got), len(want), err)
		}
		files, err := os.ReadDir(dir)
		if err != nil || len(files) != 1 || files[0].Name() != "output.txt" {
			t.Fatalf("files left in destination directory: %v, %v", files, err)
		}
	}
	if err := downloadSFTPFile(t.Context(), client, "/interrupted", target); err == nil {
		t.Fatal("interrupted transfer succeeded")
	}
	if faults.read.Load() == 0 {
		t.Fatal("fixture did not start transferring data before the failure")
	}
	assertFiles([]byte("original"))
	if err := downloadSFTPFile(t.Context(), client, "/truncated", target); err == nil ||
		!strings.Contains(err.Error(), "remote file size changed") {
		t.Fatalf("short transfer error = %v", err)
	}
	assertFiles([]byte("original"))
	if err := downloadSFTPFile(t.Context(), client, "/complete", target); err != nil {
		t.Fatal(err)
	}
	assertFiles(content)
	if err := downloadSFTPFile(t.Context(), client, "/complete", dir); err == nil ||
		!strings.Contains(err.Error(), "destination must be a regular file") {
		t.Fatalf("directory replacement error = %v", err)
	}
	assertFiles(content)
}

func newInMemorySFTPClient(t *testing.T, handlers sftp.Handlers) *sftp.Client {
	t.Helper()
	local, remote := net.Pipe()
	server := sftp.NewRequestServer(remote, handlers)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer server.Close()
		_ = server.Serve()
	}()
	t.Cleanup(func() {
		_ = local.Close()
		<-done
	})
	client, err := sftp.NewClientPipe(local, local)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

type interruptedSFTPReader struct {
	sftp.FileReader
	read atomic.Int64
}

func (h *interruptedSFTPReader) Fileread(request *sftp.Request) (io.ReaderAt, error) {
	reader, err := h.FileReader.Fileread(request)
	if err != nil || request.Filepath == "/complete" {
		return reader, err
	}
	return limitedSFTPReader{ReaderAt: reader, read: &h.read, truncated: request.Filepath == "/truncated"}, nil
}

type limitedSFTPReader struct {
	io.ReaderAt
	read      *atomic.Int64
	truncated bool
}

func (r limitedSFTPReader) ReadAt(p []byte, offset int64) (int, error) {
	if offset >= 32*1024 {
		if r.truncated {
			return 0, io.EOF
		}
		return 0, errors.New("fixture read stopped")
	}
	n, err := r.ReaderAt.ReadAt(p, offset)
	r.read.Add(int64(n))
	return n, err
}
