// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azfiles

import (
	"fmt"
	"io"
	"net/http"
	"syscall"

	"github.com/Azure/azure-storage-fuse/v2/internal"
	"golang.org/x/sys/unix"
)

func (s *filesSuite) TestDescriptorAttrUsesOnlyOriginalID() {
	const id = "11529215046068469777"
	byID := func(replyID string) request {
		return func(w http.ResponseWriter, r *http.Request) {
			s.Equal("/account/share", r.URL.Path)
			s.Equal("fileid="+id, r.URL.RawQuery)
			s.properties(replyID, 53, nil)(w, r)
		}
	}
	b := s.server(s.properties(id, 17, nil), byID(id), byID("57"), s.properties("57", 61, nil))
	h, err := b.OpenFile(internal.OpenFileOptions{Name: "old"})
	s.Require().NoError(err)
	o := internal.GetAttrOptions{Name: "old", Handle: h}
	a, err := b.GetAttr(o)
	s.Require().NoError(err)
	s.Equal(uint64(11529215046068469777), a.Inode)
	s.EqualValues(53, a.Size)
	_, err = b.GetAttr(o)
	s.ErrorIs(err, syscall.ESTALE)
	_, err = b.GetAttr(internal.GetAttrOptions{Name: "old"})
	s.ErrorIs(err, syscall.ESTALE)
	s.NoError(b.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
}

func (s *filesSuite) TestTruncateBorrowsOnlyMatchingLease() {
	var id string
	b := s.server(s.acquire(&id), s.properties("35", 73, &id), s.properties("35", 73, nil),
		s.properties("35", 73, &id), func(w http.ResponseWriter, r *http.Request) {
			s.Equal(id, r.Header.Get("x-ms-lease-id"))
			s.Equal("12", r.Header.Get("x-ms-content-length"))
		}, s.properties("42", 15, nil), func(w http.ResponseWriter, r *http.Request) {
			s.Equal("release", r.Header.Get("x-ms-lease-action"))
		})
	h, err := b.OpenFile(internal.OpenFileOptions{Name: "file", Flags: syscall.O_RDWR})
	s.Require().NoError(err)
	o := internal.TruncateFileOptions{Name: "file", NewSize: 12}
	s.NoError(b.TruncateFile(o))
	s.ErrorIs(b.TruncateFile(o), syscall.ESTALE)
	s.NoError(b.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
}

func (s *filesSuite) TestPunchClampsAtEOFUnderLease() {
	var id string
	b := s.server(s.properties("83", 3001, nil), s.acquire(&id), s.properties("83", 3001, &id),
		func(w http.ResponseWriter, r *http.Request) {
			s.Equal("clear", r.Header.Get("x-ms-write"))
			s.Equal("bytes=771-3000", r.Header.Get("x-ms-range"))
			s.Equal(id, r.Header.Get("x-ms-lease-id"))
			s.Zero(r.ContentLength)
			w.WriteHeader(http.StatusCreated)
		}, func(w http.ResponseWriter, r *http.Request) { s.Equal("release", r.Header.Get("x-ms-lease-action")) })
	b.writeMode = sharedRange
	h, err := b.OpenFile(internal.OpenFileOptions{Name: "data", Flags: syscall.O_RDWR})
	s.Require().NoError(err)
	s.NoError(b.PunchHole(h, 771, 10000))
	s.NoError(b.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
}

func (s *filesSuite) TestSeekCoalescesExtentsAcrossWindows() {
	const window = 64 << 20
	const size = window + 4096
	head := func(w http.ResponseWriter, r *http.Request) {
		s.properties("83", size, nil)(w, r)
		w.Header().Set("ETag", `"original"`)
	}
	page := func(start, end int, xml, tag string) request {
		return func(w http.ResponseWriter, r *http.Request) {
			s.Equal("rangelist", r.URL.Query().Get("comp"))
			s.Equal(fmt.Sprintf("bytes=%d-%d", start, end), r.Header.Get("x-ms-range"))
			w.Header().Set("ETag", tag)
			w.Header().Set("x-ms-content-length", fmt.Sprint(size))
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, "<Ranges>"+xml+"</Ranges>")
		}
	}
	b := s.server(head, head,
		page(0, window-1, fmt.Sprintf("<Range><Start>0</Start><End>%d</End></Range>", window-1), `"original"`),
		page(window, size-1, fmt.Sprintf("<Range><Start>%d</Start><End>%d</End></Range>", window, window+511), `"original"`),
		head, page(window, size-1, "", `"original"`), head, page(window, size-1, "", `"changed"`))
	h, err := b.OpenFile(internal.OpenFileOptions{Name: "data"})
	s.Require().NoError(err)
	n, err := b.SeekExtent(h, 1, unix.SEEK_HOLE)
	s.NoError(err)
	s.EqualValues(window+512, n)
	_, err = b.SeekExtent(h, window+1, unix.SEEK_DATA)
	s.ErrorIs(err, syscall.ENXIO)
	_, err = b.SeekExtent(h, window, unix.SEEK_DATA)
	s.ErrorIs(err, syscall.EAGAIN)
	s.ErrorIs(b.PunchHole(h, 1, 1), syscall.EBADF)
	s.NoError(b.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
}

func (s *filesSuite) TestCreateCollisionUsesWinnerPermissions() {
	a := &internal.ObjAttr{Owner: &internal.Ownership{UID: 17, GID: 24}, Mode: 0640}
	o := internal.CreateFileOptions{Owner: &internal.Ownership{UID: 19, GID: 25}, Flags: syscall.O_CREAT}
	s.False(allowsOpen(a, o))
	o.Groups = []uint32{24}
	s.True(allowsOpen(a, o))
	o.Flags |= syscall.O_TRUNC
	s.False(allowsOpen(a, o))
	o.Owner.UID = 17
	s.True(allowsOpen(a, o))
}
