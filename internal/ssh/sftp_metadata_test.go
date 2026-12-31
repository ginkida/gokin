package ssh

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pkg/sftp"
)

// metadataSFTPServer reports /service.conf as owned by another account and
// answers chown and chmod with the configured errors.
type metadataSFTPServer struct {
	sftp.FileLister
	sftp.FileCmder
	chown, chmod error
	reportedSize map[string]int64
	calls        []string
}

type metadataFileInfo struct {
	os.FileInfo
	owner uint32
	size  int64
}

func (i metadataFileInfo) Uid() uint32 { return i.owner }
func (i metadataFileInfo) Gid() uint32 { return i.owner }
func (i metadataFileInfo) Size() int64 { return i.size }

type metadataListing struct {
	sftp.ListerAt
	server *metadataSFTPServer
	path   string
}

func (l metadataListing) ListAt(entries []os.FileInfo, offset int64) (int, error) {
	n, err := l.ListerAt.ListAt(entries, offset)
	for i := range entries[:n] {
		info := metadataFileInfo{FileInfo: entries[i], size: entries[i].Size()}
		if l.path == "/service.conf" {
			info.owner = 33
		}
		if size, ok := l.server.reportedSize[l.path]; ok {
			info.size = size
		}
		entries[i] = info
	}
	return n, err
}

func (s *metadataSFTPServer) Filelist(request *sftp.Request) (sftp.ListerAt, error) {
	list, err := s.FileLister.Filelist(request)
	if err != nil || request.Method == "List" {
		return list, err
	}
	return metadataListing{ListerAt: list, server: s, path: request.Filepath}, nil
}

func (s *metadataSFTPServer) Filecmd(request *sftp.Request) error {
	if request.Method == "Setstat" {
		if request.AttrFlags().UidGid {
			s.calls = append(s.calls, "chown")
			return s.chown
		}
		if request.AttrFlags().Permissions {
			s.calls = append(s.calls, "chmod")
			return s.chmod
		}
	}
	return s.FileCmder.Filecmd(request)
}

func (s *metadataSFTPServer) PosixRename(request *sftp.Request) error {
	s.calls = append(s.calls, "rename")
	return s.FileCmder.(sftp.PosixRenameFileCmder).PosixRename(request)
}

func newMetadataSFTPClient(t *testing.T, server *metadataSFTPServer) *sftp.Client {
	t.Helper()
	handlers := sftp.InMemHandler()
	server.FileLister, server.FileCmder = handlers.FileList, handlers.FileCmd
	handlers.FileList, handlers.FileCmd = server, server
	return newInMemorySFTPClient(t, handlers)
}

func writeRemoteFixture(t *testing.T, client *sftp.Client, path, content string) {
	t.Helper()
	file, err := client.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(file, content); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func assertOnlyRemoteFile(t *testing.T, client *sftp.Client, path, want string) {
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
	if err != nil || len(files) != 1 {
		t.Fatalf("remote files = %v, %v", files, err)
	}
}

func TestSFTPUploadKeepsOwnerOfExistingFile(t *testing.T) {
	const path = "/service.conf"
	tests := []struct {
		name         string
		chown, chmod error
		calls        []string
		notice       string
		wantErr      string
	}{
		{name: "carried over", calls: []string{"chmod", "chown", "chmod", "rename"}},
		{name: "chown denied", chown: sftp.ErrSSHFxPermissionDenied, calls: []string{"chmod", "chown", "chmod"}, notice: uploadInPlaceNotice},
		{name: "chown unsupported", chown: sftp.ErrSSHFxOpUnsupported, calls: []string{"chmod", "chown", "chmod"}, notice: uploadInPlaceNotice},
		{name: "chmod unsupported", chmod: sftp.ErrSSHFxOpUnsupported, calls: []string{"chmod", "chmod"}, notice: uploadInPlaceNotice + " " + uploadModeNotice},
		{name: "chown broken", chown: errors.New("fixture disk fault"), calls: []string{"chmod", "chown"}, wantErr: "fixture disk fault"},
		{name: "chmod denied", chmod: sftp.ErrSSHFxPermissionDenied, calls: []string{"chmod"}, wantErr: "set private permissions"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := &metadataSFTPServer{chown: test.chown, chmod: test.chmod}
			client := newMetadataSFTPClient(t, server)
			writeRemoteFixture(t, client, path, "original content")
			notice, err := uploadSFTPFile(t.Context(), client, path, strings.NewReader("updated"), 7, 0640)
			want := "updated"
			if test.wantErr != "" {
				want = "original content"
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("upload error = %v, want %q", err, test.wantErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if notice != test.notice || !slices.Equal(server.calls, test.calls) {
				t.Fatalf("notice = %q, calls = %v, want %q, %v", notice, server.calls, test.notice, test.calls)
			}
			assertOnlyRemoteFile(t, client, path, want)
		})
	}
}

func TestSFTPUploadWithoutChmodSupportCreatesFile(t *testing.T) {
	client := newMetadataSFTPClient(t, &metadataSFTPServer{chmod: sftp.ErrSSHFxOpUnsupported})
	notice, err := uploadSFTPFile(t.Context(), client, "/new.txt", strings.NewReader("new"), 3, 0644)
	if err != nil || notice != uploadModeNotice {
		t.Fatalf("notice = %q, error = %v", notice, err)
	}
	assertOnlyRemoteFile(t, client, "/new.txt", "new")

	client = newMetadataSFTPClient(t, &metadataSFTPServer{chmod: sftp.ErrSSHFxPermissionDenied})
	if _, err := uploadSFTPFile(t.Context(), client, "/new.txt", strings.NewReader("new"), 3, 0644); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("denied chmod error = %v", err)
	}
}

func TestSFTPTransfersAcceptGrowingSource(t *testing.T) {
	client := newMetadataSFTPClient(t, &metadataSFTPServer{})
	if _, err := uploadSFTPFile(t.Context(), client, "/service.conf", strings.NewReader("line\nappended"), 5, 0644); err != nil {
		t.Fatalf("growing local source: %v", err)
	}
	assertOnlyRemoteFile(t, client, "/service.conf", "line\n")

	for _, size := range []int64{0, 4} {
		client := newMetadataSFTPClient(t, &metadataSFTPServer{reportedSize: map[string]int64{"/app.log": size}})
		writeRemoteFixture(t, client, "/app.log", "line\nappended")
		local := filepath.Join(t.TempDir(), "app.log")
		if err := downloadSFTPFile(t.Context(), client, "/app.log", local); err != nil {
			t.Fatalf("remote file larger than its reported size %d: %v", size, err)
		}
		if got, err := os.ReadFile(local); err != nil || string(got) != "line\nappended" {
			t.Fatalf("downloaded = %q, %v", got, err)
		}
	}
}
