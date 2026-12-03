// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azfiles

import (
	"io"
	"net/http"
	"strings"
	"syscall"

	"github.com/Azure/azure-storage-fuse/v2/common/config"
	"github.com/Azure/azure-storage-fuse/v2/internal"
)

func mfFixture() string {
	return "XSym\n0009\n8c4677b0297d2b698195c5b038b6dfe5\n../target\n" + strings.Repeat(" ", 1014)
}

func (s *filesSuite) TestMFFormat() {
	buf, err := encodeMF("../target")
	s.Require().NoError(err)
	s.Equal(mfFixture(), string(buf))
	for _, target := range []string{"../target", "/absolute/\u8def\u5f84\n", strings.Repeat("z", 1023), strings.Repeat("z", 1024)} {
		buf, err = encodeMF(target)
		s.Require().NoError(err)
		s.Len(buf, 1067)
		s.Equal(target, string(buf[43:43+len(target)]))
		got, err := decodeMF(buf)
		s.NoError(err)
		s.Equal(target, got)
	}
	for _, bad := range []string{"", strings.Repeat(" ", 1067), strings.Replace(mfFixture(), "0009", "1025", 1),
		strings.Replace(mfFixture(), "0009", "+009", 1), strings.Replace(mfFixture(), "6dfe5", "6dfe4", 1)} {
		target, err := decodeMF([]byte(bad))
		s.NoError(err)
		s.Empty(target)
	}
	_, err = encodeMF(strings.Repeat("x", 1025))
	s.ErrorIs(err, syscall.ENAMETOOLONG)
	_, err = encodeMF("a\x00b")
	s.ErrorIs(err, syscall.EINVAL)
}

func (s *filesSuite) TestMFConfiguration() {
	s.T().Setenv("AZURE_STORAGE_KEY", "")
	s.T().Cleanup(config.ResetConfig)
	for _, tc := range []struct {
		field, message string
		enabled        bool
	}{
		{"", "AZURE_STORAGE_KEY", false}, {"  mfsymlinks: true", "AZURE_STORAGE_KEY", true},
		{"  mfsymlinks: invalid", "invalid configuration", false},
	} {
		config.ResetConfig()
		s.Require().NoError(config.ReadConfigFromReader(strings.NewReader("azfiles:\n  account-name: storage123\n  share: share123\n" + tc.field)))
		b := new(backend)
		s.ErrorContains(b.Configure(true), tc.message)
		s.Equal(tc.enabled, b.MFSymlinks())
	}
}

func (s *filesSuite) TestMFDiscovery() {
	get := func(data string) request {
		return func(w http.ResponseWriter, r *http.Request) {
			s.Equal(http.MethodGet, r.Method)
			s.Equal("/account/share/link", r.URL.Path)
			w.Header().Set("Content-Length", "1067")
			w.Header().Set("x-ms-file-id", "77")
			_, _ = io.WriteString(w, data)
		}
	}
	head := s.properties("77", 1067, nil)
	b := s.server(head, head, get(mfFixture()), get(mfFixture()), head, get(strings.Repeat("x", 1067)),
		head, func(w http.ResponseWriter, _ *http.Request) {
			serviceFailure(w, http.StatusForbidden, "AuthorizationFailure")
		},
		head, get("XSym\n"), func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<EnumerationResults><Entries><File><Name>link</Name><FileId>77</FileId><Properties><Content-Length>1067</Content-Length></Properties></File><File><Name>data</Name><FileId>78</FileId><Properties><Content-Length>7</Content-Length></Properties></File></Entries></EnumerationResults>`)
		}, get(mfFixture()))
	lookup := internal.GetAttrOptions{Name: "link"}
	a, err := b.GetAttr(lookup)
	s.Require().NoError(err)
	s.False(a.IsSymlink())
	s.EqualValues(1067, a.Size)
	_, err = b.ReadLink(internal.ReadLinkOptions{Name: "link"})
	s.ErrorIs(err, syscall.EOPNOTSUPP)
	s.ErrorIs(b.CreateLink(internal.CreateLinkOptions{Name: "link", Target: "target"}), syscall.EOPNOTSUPP)

	b.mfsymlinks = true
	a, err = b.GetAttr(lookup)
	s.Require().NoError(err)
	s.True(a.IsSymlink())
	s.EqualValues(0777, a.Mode)
	s.EqualValues(9, a.Size)
	target, err := b.ReadLink(internal.ReadLinkOptions{Name: "link"})
	s.NoError(err)
	s.Equal("../target", target)
	a, err = b.GetAttr(lookup)
	s.Require().NoError(err)
	s.False(a.IsSymlink())
	s.EqualValues(1067, a.Size)
	_, err = b.GetAttr(lookup)
	s.ErrorIs(err, syscall.EACCES)
	_, err = b.GetAttr(lookup)
	s.ErrorIs(err, io.ErrUnexpectedEOF)

	entries, err := b.ReadDir(internal.ReadDirOptions{})
	s.Require().NoError(err)
	s.Require().Len(entries, 2)
	s.True(entries[0].IsSymlink())
	s.EqualValues(9, entries[0].Size)
	s.False(entries[1].IsSymlink())
}

func (s *filesSuite) TestMFFailedUploadNeverPublishes() {
	var id string
	b := s.server(func(w http.ResponseWriter, r *http.Request) {
		s.Equal("directory", r.URL.Query().Get("restype"))
		w.WriteHeader(http.StatusCreated)
	}, func(w http.ResponseWriter, r *http.Request) {
		s.Equal("1067", r.Header.Get("x-ms-content-length"))
		s.Equal("O:"+userSID+"G:"+groupSID+"D:P(A;;0x12019f;;;"+userSID+")(A;;0x120089;;;"+groupSID+")(A;;0x120089;;;WD)", r.Header.Get("x-ms-file-permission"))
		w.WriteHeader(http.StatusCreated)
	}, s.acquire(&id), func(w http.ResponseWriter, r *http.Request) {
		s.Equal("range", r.URL.Query().Get("comp"))
		s.Contains(r.URL.Path, "/.filefuse-")
		s.Equal(id, r.Header.Get("x-ms-lease-id"))
		body, err := io.ReadAll(r.Body)
		s.NoError(err)
		s.Equal(mfFixture(), string(body))
		serviceFailure(w, http.StatusServiceUnavailable, "ServerBusy")
	}, func(w http.ResponseWriter, r *http.Request) {
		s.Equal(http.MethodDelete, r.Method)
		s.True(strings.HasSuffix(r.URL.Path, "/new"))
		s.Equal(id, r.Header.Get("x-ms-lease-id"))
		w.WriteHeader(http.StatusAccepted)
	}, func(w http.ResponseWriter, r *http.Request) {
		s.Equal(http.MethodDelete, r.Method)
		s.Equal("directory", r.URL.Query().Get("restype"))
		w.WriteHeader(http.StatusAccepted)
	})
	b.mfsymlinks = true
	s.mapped(b)
	err := b.CreateLink(internal.CreateLinkOptions{Name: "link", Target: "../target", Owner: &internal.Ownership{UID: 17, GID: 24}})
	s.ErrorIs(err, syscall.EIO)
	s.NoError(b.Stop())
}
