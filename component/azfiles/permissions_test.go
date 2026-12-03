// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azfiles

import (
	"io/fs"
	"strings"
	"syscall"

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
