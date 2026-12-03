// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azfiles

import (
	"fmt"
	"io/fs"
	"net/http"
	"strings"
	"syscall"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common/config"
	"github.com/Azure/azure-storage-fuse/v2/internal"
)

const (
	userSID  = "S-1-5-21-1-2-3-1001"
	groupSID = "S-1-5-21-1-2-3-2001"
)

func (s *filesSuite) mapped(b *backend) {
	m, err := newSIDMap(map[string]string{"17": userSID, "18": "S-1-5-21-1-2-3-1002"}, map[string]string{"24": groupSID})
	s.Require().NoError(err)
	b.ids = m
}

func (s *filesSuite) TestMappedModes() {
	b := &backend{}
	s.mapped(b)
	owner := &internal.Ownership{UID: 17, GID: 24}
	for _, mode := range []fs.FileMode{0, 0600, 0640, 0644, 0755, 0777} {
		acl, err := b.ids.encode(owner, mode, false)
		s.Require().NoError(err)
		actualOwner, actualMode, err := b.ids.decode(acl, false)
		s.Require().NoError(err)
		s.Equal(owner, actualOwner)
		s.Equal(mode, actualMode)
	}
	private, err := b.ids.encode(owner, 0600, false)
	s.Require().NoError(err)
	s.Equal("O:"+userSID+"G:"+groupSID+"D:P(A;;0x12019f;;;"+userSID+")", private)
	for _, unsafe := range []string{
		strings.Replace(private, "D:P", "D:", 1), private + "(A;;FR;;;WD)",
		strings.Replace(private, "(A;", "(D;", 1), private + "(A;;FA;;;SY)",
		strings.Replace(private, "(A;;", "(A;OICI;", 1),
		strings.Replace(private, "0x12019f", "FA", 1), private + "S:(AU;SA;FA;;;WD)",
	} {
		_, _, err = b.ids.decode(unsafe, false)
		s.ErrorIs(err, syscall.EOPNOTSUPP)
	}
	_, err = b.ids.encode(owner, 0007, false)
	s.ErrorIs(err, syscall.EOPNOTSUPP)
	_, err = b.ids.encode(owner, 04755, false)
	s.ErrorIs(err, syscall.EOPNOTSUPP)
}

func (s *filesSuite) TestSIDMapConfig() {
	for _, tc := range []struct{ user, group string }{{"WD", groupSID}, {userSID, userSID}, {userSID + "(A;;FA;;;WD)", groupSID}} {
		_, err := newSIDMap(map[string]string{"1000": tc.user}, map[string]string{"1000": tc.group})
		s.Error(err)
	}
	config.ResetConfig()
	s.T().Cleanup(config.ResetConfig)
	s.Require().NoError(config.ReadConfigFromReader(strings.NewReader("azfiles:\n  uid-map:\n    '17': " + userSID + "\n  gid-map:\n    '24': " + groupSID + "\n")))
	var opt options
	s.Require().NoError(config.UnmarshalKey(compName, &opt))
	m, err := newSIDMap(opt.Users, opt.Groups)
	s.Require().NoError(err)
	s.Require().NotNil(m)
	s.Equal(userSID, m.users.byID[17])
}

func (s *filesSuite) TestPrivateCreation() {
	b := s.server(func(w http.ResponseWriter, r *http.Request) {
		s.Equal("directory", r.URL.Query().Get("restype"))
		s.Contains(r.Header.Get("x-ms-file-permission"), "D:P(A;;0x1201ff;;;"+userSID+")")
		w.WriteHeader(http.StatusCreated)
	}, func(w http.ResponseWriter, r *http.Request) {
		s.Equal("O:"+userSID+"G:"+groupSID+"D:P(A;;0x12019f;;;"+userSID+")", r.Header.Get("x-ms-file-permission"))
		s.Equal("Restore", r.Header.Get("x-ms-file-property-semantics"))
		serviceFailure(w, http.StatusForbidden, "AuthorizationFailure")
	}, func(w http.ResponseWriter, r *http.Request) {
		s.Equal(http.MethodDelete, r.Method)
		w.WriteHeader(http.StatusAccepted)
	})
	s.mapped(b)
	_, err := b.CreateFile(internal.CreateFileOptions{Name: "data", Mode: 0600, Owner: &internal.Ownership{UID: 17, GID: 24}})
	s.ErrorIs(err, syscall.EACCES)
	_, err = b.CreateFile(internal.CreateFileOptions{Name: "other", Mode: 0600})
	s.ErrorIs(err, syscall.EACCES)
}

func (s *filesSuite) TestDirectoryPermissionRoundTrip() {
	current := "O:" + userSID + "G:" + groupSID + "D:P(A;;0x1201ff;;;" + userSID + ")(A;;FX;;;" + groupSID + ")"
	steps := func() []request {
		return []request{func(w http.ResponseWriter, r *http.Request) {
			serviceFailure(w, 409, "ResourceTypeMismatch")
		}, func(w http.ResponseWriter, r *http.Request) {
			s.Equal("directory", r.URL.Query().Get("restype"))
			w.Header().Set("x-ms-file-permission-key", "p")
			w.Header().Set("x-ms-file-id", "72")
		}, func(w http.ResponseWriter, r *http.Request) {
			s.Equal("filepermission", r.URL.Query().Get("comp"))
			s.Equal("p", r.Header.Get("x-ms-file-permission-key"))
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"permission":%q}`, current)
		}}
	}
	update := func(w http.ResponseWriter, r *http.Request) {
		s.Equal(http.MethodPut, r.Method)
		current = r.Header.Get("x-ms-file-permission")
		s.NotEmpty(current)
		s.Empty(r.Header.Get("x-ms-file-last-write-time"))
	}
	var calls []request
	calls = append(calls, steps()...)
	calls = append(calls, update)
	calls = append(calls, steps()...)
	calls = append(calls, update)
	calls = append(calls, steps()...)
	b := s.server(calls...)
	s.mapped(b)
	s.Require().NoError(b.Chmod(internal.ChmodOptions{Name: "dir", Mode: 0750}))
	s.Require().NoError(b.Chown(internal.ChownOptions{Name: "dir", Owner: 18, Group: -1}))
	a, err := b.GetAttr(internal.GetAttrOptions{Name: "dir"})
	s.Require().NoError(err)
	s.Equal(&internal.Ownership{UID: 18, GID: 24}, a.Owner)
	s.Equal(fs.FileMode(0750), a.Mode)
	s.False(a.IsModeDefault())
}

func (s *filesSuite) TestSetMtimeUsesOpenLeaseAndPreservesHeaders() {
	mt := time.Unix(1600000000, 123456789)
	var id string
	b := s.server(s.acquire(&id), s.properties("one", 3, &id), func(w http.ResponseWriter, r *http.Request) {
		s.properties("one", 3, &id)(w, r)
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "private")
	}, func(w http.ResponseWriter, r *http.Request) {
		s.Equal(id, r.Header.Get("x-ms-lease-id"))
		s.Equal("2020-09-13T12:26:40.1234567Z", r.Header.Get("x-ms-file-last-write-time"))
		s.Equal("image/png", r.Header.Get("x-ms-content-type"))
		s.Equal("private", r.Header.Get("x-ms-cache-control"))
		s.Empty(r.Header.Get("x-ms-content-length"))
		s.Empty(r.Header.Get("x-ms-file-permission"))
	}, s.properties("replacement", 3, &id), func(w http.ResponseWriter, r *http.Request) {
		s.Equal("release", r.Header.Get("x-ms-lease-action"))
	})
	h, err := b.OpenFile(internal.OpenFileOptions{Name: "file", Flags: syscall.O_WRONLY})
	s.Require().NoError(err)
	opts := internal.SetMtimeOptions{Name: "file", Handle: h, Mtime: mt}
	s.NoError(b.SetMtime(opts))
	s.ErrorIs(b.SetMtime(opts), syscall.ESTALE)
	s.NoError(b.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
}

func (s *filesSuite) TestPathOnlySetattrRejectsReplacedOpenFile() {
	b := s.server(s.properties("original", 0, nil), s.properties("replacement", 0, nil))
	h, err := b.OpenFile(internal.OpenFileOptions{Name: "data"})
	s.Require().NoError(err)
	s.ErrorIs(b.SetMtime(internal.SetMtimeOptions{Name: "data", Mtime: time.Now()}), syscall.ESTALE)
	s.NoError(b.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
}
