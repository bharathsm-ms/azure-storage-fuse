// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azfiles

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/file"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/share"
	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/config"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/stretchr/testify/suite"
)

type filesSuite struct{ suite.Suite }

func TestAzureFiles(t *testing.T) { suite.Run(t, new(filesSuite)) }

func (s *filesSuite) SetupTest() {
	s.Require().NoError(log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}))
}

type request func(http.ResponseWriter, *http.Request)

func (s *filesSuite) server(steps ...request) *backend {
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(count.Add(1)) - 1
		if i >= len(steps) {
			s.T().Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(500)
			return
		}
		steps[i](w, r)
	}))
	s.T().Cleanup(func() { server.Close(); s.EqualValues(len(steps), count.Load()) })
	opts := &share.ClientOptions{}
	opts.Retry.MaxRetries = -1
	client, err := share.NewClientWithNoCredential(server.URL+"/account/share", opts)
	s.Require().NoError(err)
	return &backend{writeMode: exclusive, root: client.NewRootDirectoryClient(), share: client, fileByID: func(id string) (*file.Client, error) {
		return file.NewClientWithNoCredential(client.URL()+"?fileid="+id, (*file.ClientOptions)(opts))
	}}
}

func (s *filesSuite) properties(id string, size int, leaseID *string) request {
	return func(w http.ResponseWriter, r *http.Request) {
		s.Equal(http.MethodHead, r.Method)
		if leaseID != nil {
			s.Equal(*leaseID, r.Header.Get("x-ms-lease-id"))
		}
		w.Header().Set("x-ms-file-id", id)
		w.Header().Set("Content-Length", fmt.Sprint(size))
	}
}

func (s *filesSuite) acquire(id *string) request {
	return func(w http.ResponseWriter, r *http.Request) {
		s.Equal("acquire", r.Header.Get("x-ms-lease-action"))
		*id = r.Header.Get("x-ms-proposed-lease-id")
		s.NotEmpty(*id)
		w.Header().Set("x-ms-lease-id", *id)
		w.WriteHeader(http.StatusCreated)
	}
}

func serviceFailure(w http.ResponseWriter, status int, code string) {
	w.Header().Set("x-ms-error-code", code)
	w.WriteHeader(status)
}

func (s *filesSuite) release(id *string) request {
	return func(w http.ResponseWriter, r *http.Request) {
		s.Equal("release", r.Header.Get("x-ms-lease-action"))
		s.Equal(*id, r.Header.Get("x-ms-lease-id"))
	}
}

func (s *filesSuite) TestLeasePerWriteRejectsReplacement() {
	var id string
	b := s.server(s.properties("17", 4, nil),
		s.acquire(&id), s.properties("28", 4, &id), s.release(&id),
		s.acquire(&id), s.properties("28", 4, &id), s.release(&id))
	b.writeMode = leasePerWrite
	h, err := b.OpenFile(internal.OpenFileOptions{Name: "data", Flags: syscall.O_RDWR})
	s.Require().NoError(err)
	for _, offset := range []int64{0, 9} {
		n, err := b.WriteFile(&internal.WriteFileOptions{Handle: h, Offset: offset, Data: []byte("X")})
		s.ErrorIs(err, syscall.ESTALE)
		s.Zero(n)
	}
	s.NoError(b.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
	s.NoError(b.Stop())
}

func (s *filesSuite) TestLeasePerWriteGuardsGrowthAndEveryChunk() {
	var id string
	const size = file.MaxUpdateRangeBytes + 1
	upload := func(span string, fail bool) request {
		return func(w http.ResponseWriter, r *http.Request) {
			s.Equal("range", r.URL.Query().Get("comp"))
			s.Equal(id, r.Header.Get("x-ms-lease-id"))
			s.Equal(span, r.Header.Get("x-ms-range"))
			if fail {
				serviceFailure(w, 409, "FileLockConflict")
			} else {
				w.WriteHeader(http.StatusCreated)
			}
		}
	}
	b := s.server(s.properties("17", 1, nil), func(w http.ResponseWriter, r *http.Request) {
		s.Equal("acquire", r.Header.Get("x-ms-lease-action"))
		serviceFailure(w, 409, "LeaseAlreadyPresent")
	}, s.acquire(&id), s.properties("17", 1, &id), func(w http.ResponseWriter, r *http.Request) {
		s.Equal("properties", r.URL.Query().Get("comp"))
		s.Equal(fmt.Sprint(size), r.Header.Get("x-ms-content-length"))
		s.Equal(id, r.Header.Get("x-ms-lease-id"))
	}, upload("bytes=0-4194303", false), upload("bytes=4194304-4194304", true), s.release(&id),
		s.acquire(&id), s.properties("17", size, &id), upload("bytes=1-1", false), s.release(&id))
	b.writeMode = leasePerWrite
	h, err := b.OpenFile(internal.OpenFileOptions{Name: "data", Flags: syscall.O_RDWR})
	s.Require().NoError(err)
	o := &internal.WriteFileOptions{Handle: h, Data: make([]byte, size)}
	n, err := b.WriteFile(o)
	s.ErrorIs(err, syscall.EBUSY)
	s.Zero(n)
	n, err = b.WriteFile(o)
	s.ErrorIs(err, syscall.EAGAIN)
	s.Equal(file.MaxUpdateRangeBytes, n)
	n, err = b.WriteFile(&internal.WriteFileOptions{Handle: h, Offset: 1, Data: []byte("X")})
	s.NoError(err)
	s.Equal(1, n)
	s.NoError(b.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
	s.NoError(b.Stop())
}

func (s *filesSuite) TestTruncateCannotBorrowInFlightWriteLease() {
	var id string
	b := s.server(s.acquire(&id), s.properties("17", 4, nil), func(w http.ResponseWriter, r *http.Request) {
		s.Equal("acquire", r.Header.Get("x-ms-lease-action"))
		serviceFailure(w, 409, "LeaseAlreadyPresent")
	}, s.release(&id))
	b.writeMode = leasePerWrite
	l, err := b.acquire(b.file("data"))
	s.Require().NoError(err)
	s.ErrorIs(b.TruncateFile(internal.TruncateFileOptions{Name: "data", NewSize: 0}), syscall.EBUSY)
	s.NoError(b.release(l))
}

func (s *filesSuite) TestSharedGrowthDoesNotUndoAnotherWriter() {
	var id string
	b := s.server(s.properties("first", 4, nil), s.properties("first", 4, nil), s.acquire(&id),
		s.properties("first", 16, &id), func(w http.ResponseWriter, r *http.Request) {
			s.Equal("range", r.URL.Query().Get("comp"))
			s.Equal(id, r.Header.Get("x-ms-lease-id"))
			s.Equal("bytes=6-7", r.Header.Get("x-ms-range"))
			body, err := io.ReadAll(r.Body)
			s.NoError(err)
			s.Equal("xy", string(body))
			w.WriteHeader(http.StatusCreated)
		}, func(w http.ResponseWriter, r *http.Request) {
			s.Equal("release", r.Header.Get("x-ms-lease-action"))
			s.Equal(id, r.Header.Get("x-ms-lease-id"))
		})
	b.writeMode = sharedRange
	h, err := b.OpenFile(internal.OpenFileOptions{Name: "data", Flags: syscall.O_WRONLY})
	s.Require().NoError(err)
	n, err := b.WriteFile(&internal.WriteFileOptions{Handle: h, Offset: 6, Data: []byte("xy")})
	s.Require().NoError(err)
	s.Equal(2, n)
	s.NoError(b.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
	s.NoError(b.Stop())
}

func (s *filesSuite) TestConflictReturnsOnlyCommittedPrefix() {
	b := s.server(s.properties("first", file.MaxUpdateRangeBytes+1, nil),
		s.properties("first", file.MaxUpdateRangeBytes+1, nil), func(w http.ResponseWriter, r *http.Request) {
			s.Equal("bytes=0-4194303", r.Header.Get("x-ms-range"))
			s.Empty(r.Header.Get("x-ms-lease-id"))
			w.WriteHeader(http.StatusCreated)
		}, func(w http.ResponseWriter, r *http.Request) {
			s.Equal("bytes=4194304-4194304", r.Header.Get("x-ms-range"))
			serviceFailure(w, 409, "FileLockConflict")
		})
	b.writeMode = sharedRange
	h, err := b.OpenFile(internal.OpenFileOptions{Name: "a", Flags: syscall.O_RDWR})
	s.Require().NoError(err)
	n, err := b.WriteFile(&internal.WriteFileOptions{Handle: h, Data: make([]byte, file.MaxUpdateRangeBytes+1)})
	s.ErrorIs(err, syscall.EAGAIN)
	s.Equal(file.MaxUpdateRangeBytes, n)
}

func (s *filesSuite) TestReadDoesNotReturnReplacementData() {
	b := s.server(s.properties("first", 4, nil), func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-ms-file-id", "replacement")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "data")
	}, func(w http.ResponseWriter, r *http.Request) { serviceFailure(w, 416, "InvalidRange") }, s.properties("first", 4, nil))
	h, err := b.OpenFile(internal.OpenFileOptions{Name: "data"})
	s.Require().NoError(err)
	buf := make([]byte, 4)
	n, err := b.ReadInBuffer(&internal.ReadInBufferOptions{Handle: h, Data: buf})
	s.ErrorIs(err, syscall.ESTALE)
	s.Zero(n)
	s.Equal(make([]byte, 4), buf)
	n, err = b.ReadInBuffer(&internal.ReadInBufferOptions{Handle: h, Offset: 8, Data: buf})
	s.ErrorIs(err, io.EOF)
	s.Zero(n)
}

func (s *filesSuite) TestReadDirPaginates() {
	page := func(marker, next, entries string) request {
		return func(w http.ResponseWriter, r *http.Request) {
			s.Equal("/account/share/nested", r.URL.Path)
			s.Equal(marker, r.URL.Query().Get("marker"))
			w.Header().Set("Content-Type", "application/xml")
			_, _ = fmt.Fprintf(w, "<EnumerationResults><Entries>%s</Entries><NextMarker>%s</NextMarker></EnumerationResults>", entries, next)
		}
	}
	b := s.server(page("", "page+2", "<Directory><Name>dir #1</Name><FileId>3</FileId></Directory>"),
		page("page+2", "", "<File><Name>100%</Name><FileId>4</FileId><Properties><Content-Length>7</Content-Length></Properties></File>"))
	entries, err := b.ReadDir(internal.ReadDirOptions{Name: "nested"})
	s.Require().NoError(err)
	s.Require().Len(entries, 2)
	s.True(entries[0].IsDir())
	s.Equal("nested/dir #1", entries[0].Path)
	s.False(entries[1].IsDir())
	s.Equal("nested/100%", entries[1].Path)
	s.EqualValues(7, entries[1].Size)
}

func (s *filesSuite) TestRejectUnsafeConfiguration() {
	s.T().Setenv("AZURE_STORAGE_KEY", "")
	for _, tc := range []struct{ account, mode, want, effective string }{
		{"untrusted.example", "exclusive", "valid account-name", ""},
		{"storage123", "smb", "write-mode must be", ""},
		{"storage123", "", "AZURE_STORAGE_KEY is required", exclusive},
		{"storage123", "exclusive", "AZURE_STORAGE_KEY is required", exclusive},
		{"storage123", "shared-range", "AZURE_STORAGE_KEY is required", sharedRange},
		{"storage123", "lease-per-write", "AZURE_STORAGE_KEY is required", leasePerWrite},
	} {
		config.ResetConfig()
		cfg := fmt.Sprintf("azfiles:\n  account-name: %s\n  share: share123\n  write-mode: %s\n", tc.account, tc.mode)
		s.Require().NoError(config.ReadConfigFromReader(strings.NewReader(cfg)))
		b := new(backend)
		s.ErrorContains(b.Configure(true), tc.want)
		s.Equal(tc.effective, b.writeMode)
	}
	config.ResetConfig()
}

func (s *filesSuite) TestCreateDoesNotModifyExistingDestination() {
	for _, tc := range []struct {
		flags    int
		changeID bool
		want     error
	}{
		{syscall.O_CREAT | syscall.O_EXCL | syscall.O_RDWR, false, syscall.EEXIST},
		{syscall.O_CREAT | syscall.O_RDONLY, false, nil},
		{syscall.O_CREAT | syscall.O_RDONLY, true, syscall.ESTALE},
	} {
		var id string
		steps := []request{func(w http.ResponseWriter, r *http.Request) {
			s.Equal("directory", r.URL.Query().Get("restype"))
			s.Contains(r.URL.Path, "/parent/.filefuse-")
			w.WriteHeader(http.StatusCreated)
		}, func(w http.ResponseWriter, r *http.Request) {
			s.True(strings.HasSuffix(r.URL.Path, "/new"))
			w.WriteHeader(http.StatusCreated)
		},
			s.acquire(&id), func(w http.ResponseWriter, r *http.Request) {
				s.Equal("/account/share/parent/existing", r.URL.Path)
				s.Equal("rename", r.URL.Query().Get("comp"))
				s.Equal(id, r.Header.Get("x-ms-source-lease-id"))
				s.NotEqual("true", r.Header.Get("x-ms-file-rename-replace-if-exists"))
				serviceFailure(w, 409, "ResourceAlreadyExists")
			}, func(w http.ResponseWriter, r *http.Request) {
				s.Equal(http.MethodDelete, r.Method)
				s.Contains(r.URL.Path, "/.filefuse-")
				s.Equal(id, r.Header.Get("x-ms-lease-id"))
				w.WriteHeader(http.StatusAccepted)
			}, func(w http.ResponseWriter, r *http.Request) {
				s.Equal(http.MethodDelete, r.Method)
				s.Equal("directory", r.URL.Query().Get("restype"))
				w.WriteHeader(http.StatusAccepted)
			}}
		if tc.flags&syscall.O_EXCL == 0 {
			winner := "359"
			if tc.changeID {
				winner = "360"
			}
			steps = append(steps, s.properties("359", 17, nil), s.properties(winner, 17, nil))
		}
		b := s.server(steps...)
		h, err := b.CreateFile(internal.CreateFileOptions{Name: "parent/existing", Flags: tc.flags})
		if tc.want == nil {
			s.Require().NoError(err)
			s.EqualValues(17, h.Size)
			s.NoError(b.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
		} else {
			s.ErrorIs(err, tc.want)
		}
		s.NoError(b.Stop())
	}
}

func (s *filesSuite) TestFailedReleaseIsRetriedAtUnmount() {
	var id string
	b := s.server(s.acquire(&id), s.properties("first", 0, &id), func(w http.ResponseWriter, r *http.Request) {
		s.Equal(id, r.Header.Get("x-ms-lease-id"))
		serviceFailure(w, 503, "ServerBusy")
	}, func(w http.ResponseWriter, r *http.Request) {
		s.Equal("release", r.Header.Get("x-ms-lease-action"))
		s.Equal(id, r.Header.Get("x-ms-lease-id"))
	})
	h, err := b.OpenFile(internal.OpenFileOptions{Name: "data", Flags: syscall.O_WRONLY})
	s.Require().NoError(err)
	s.NoError(b.FlushFile(internal.FlushFileOptions{Handle: h}))
	s.Error(b.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
	s.NoError(b.Stop())
}
