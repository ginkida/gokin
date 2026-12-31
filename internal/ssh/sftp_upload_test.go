package ssh

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/pkg/sftp"
)

func TestSFTPUploadPublishesOnlyCompleteFile(t *testing.T) {
	client := newInMemorySFTPClient(t, sftp.InMemHandler())
	const path = "/existing.txt"
	if _, err := uploadSFTPFile(t.Context(), client, path, strings.NewReader("original"), 8, 0644); err != nil {
		t.Fatal(err)
	}
	assertRemoteUpload := func(want string) {
		t.Helper()
		file, err := client.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		data, err := io.ReadAll(file)
		if err != nil || string(data) != want {
			t.Fatalf("remote content = %q, error = %v, want %q", data, err, want)
		}
		files, err := client.ReadDir("/")
		if err != nil || len(files) != 1 || files[0].Name() != "existing.txt" {
			t.Fatalf("remote files after upload = %v, %v", files, err)
		}
	}
	fault := errors.New("fixture source stopped")
	reader := io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(fault))
	if _, err := uploadSFTPFile(t.Context(), client, path, reader, 12, 0644); !errors.Is(err, fault) {
		t.Fatalf("partial upload error = %v", err)
	}
	assertRemoteUpload("original")

	reader = io.MultiReader(strings.NewReader("complete"), iotest.ErrReader(io.ErrUnexpectedEOF))
	if _, err := uploadSFTPFile(t.Context(), client, path, reader, 9, 0644); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("source error before expected byte count = %v", err)
	}
	assertRemoteUpload("original")

	if _, err := uploadSFTPFile(t.Context(), client, path, strings.NewReader("short"), 12, 0644); err == nil ||
		!strings.Contains(err.Error(), "local file size changed") {
		t.Fatalf("short upload error = %v", err)
	}
	assertRemoteUpload("original")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reader = io.MultiReader(uploadReaderFunc(func([]byte) (int, error) {
		cancel()
		return 0, io.EOF
	}), strings.NewReader("complete"))
	if _, err := uploadSFTPFile(ctx, client, path, reader, 8, 0644); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled upload error = %v", err)
	}
	assertRemoteUpload("original")

	if _, err := uploadSFTPFile(t.Context(), client, path, strings.NewReader("complete"), 8, 0644); err != nil {
		t.Fatal(err)
	}
	assertRemoteUpload("complete")
}

func TestSFTPUploadWithoutPosixRenameCreatesNewFileOnly(t *testing.T) {
	if err := sftp.SetSFTPExtensions(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := sftp.SetSFTPExtensions("hardlink@openssh.com", sftpPosixRename, "statvfs@openssh.com"); err != nil {
			t.Error(err)
		}
	})
	client := newInMemorySFTPClient(t, sftp.InMemHandler())
	const path = "/new.txt"
	if _, err := uploadSFTPFile(t.Context(), client, path, strings.NewReader("new"), 3, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := uploadSFTPFile(t.Context(), client, path, strings.NewReader("replace"), 7, 0644); err == nil ||
		!strings.Contains(err.Error(), "does not support atomically replacing") {
		t.Fatalf("legacy server replacement error = %v", err)
	}
	file, err := client.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil || string(data) != "new" {
		t.Fatalf("legacy server destination = %q, %v", data, err)
	}
}

type uploadReaderFunc func([]byte) (int, error)

func (read uploadReaderFunc) Read(p []byte) (int, error) { return read(p) }
