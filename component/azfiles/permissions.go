// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azfiles

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/file"
	"github.com/Azure/azure-storage-fuse/v2/internal"
)

type idMap struct {
	byID  map[uint32]string
	bySID map[string]uint32
}

type sidMap struct{ users, groups idMap }

func newSIDMap(users, groups map[string]string) (*sidMap, error) {
	if users == nil && groups == nil {
		return nil, nil
	}
	seen := make(map[string]bool)
	parse := func(entries map[string]string) (idMap, error) {
		m := idMap{map[uint32]string{}, map[string]uint32{}}
		if len(entries) == 0 {
			return m, errors.New("both uid-map and gid-map must be nonempty")
		}
		for id, sid := range entries {
			n, err := strconv.ParseUint(id, 10, 32)
			if err != nil || n == 0xffffffff || strconv.FormatUint(n, 10) != id {
				return m, fmt.Errorf("invalid Unix ID %q", id)
			}
			parts := strings.Split(sid, "-")
			if len(parts) != 8 || !strings.HasPrefix(sid, "S-1-5-21-") || seen[sid] {
				return m, fmt.Errorf("expected a unique domain account SID for Unix ID %s", id)
			}
			for _, p := range parts[4:] {
				v, err := strconv.ParseUint(p, 10, 32)
				if err != nil || strconv.FormatUint(v, 10) != p {
					return m, fmt.Errorf("invalid SID for Unix ID %s", id)
				}
			}
			seen[sid] = true
			m.byID[uint32(n)], m.bySID[sid] = sid, uint32(n)
		}
		return m, nil
	}
	u, err := parse(users)
	if err != nil {
		return nil, err
	}
	g, err := parse(groups)
	if err != nil {
		return nil, err
	}
	return &sidMap{u, g}, nil
}

// Windows allow ACEs accumulate. Only nested owner/group/other rights can be
// projected this way without accidentally granting the owner or group extra access.
func representable(mode fs.FileMode, dir bool) bool {
	u, g, o := mode>>6&7, mode>>3&7, mode&7
	return mode == mode.Perm() && g&^u == 0 && o&^g == 0 &&
		(!dir || (u&3 != 2 && g&3 != 2 && o&3 != 2))
}

const (
	fileRead    = 0x120089 // FILE_GENERIC_READ
	fileWrite   = 0x120116 // FILE_GENERIC_WRITE
	fileExecute = 0x1200a0 // FILE_GENERIC_EXECUTE
	deleteChild = 0x40
)

func accessMask(bits fs.FileMode, dir bool) uint32 {
	var mask uint32
	if bits&4 != 0 {
		mask |= fileRead
	}
	if bits&2 != 0 {
		mask |= fileWrite
		if dir {
			mask |= deleteChild
		}
	}
	if bits&1 != 0 {
		mask |= fileExecute
	}
	return mask
}

func (m *sidMap) encode(owner *internal.Ownership, mode fs.FileMode, dir bool) (string, error) {
	if owner == nil || m.users.byID[owner.UID] == "" || m.groups.byID[owner.GID] == "" {
		return "", syscall.EACCES
	}
	if !representable(mode, dir) {
		return "", syscall.EOPNOTSUPP
	}
	user, group := m.users.byID[owner.UID], m.groups.byID[owner.GID]
	var s strings.Builder
	fmt.Fprintf(&s, "O:%sG:%sD:P", user, group)
	for i, sid := range []string{user, group, "WD"} {
		if mask := accessMask(mode>>(6-3*i)&7, dir); mask != 0 {
			fmt.Fprintf(&s, "(A;;0x%x;;;%s)", mask, sid)
		}
	}
	return s.String(), nil
}

var descriptorParts = regexp.MustCompile(`^O:(S-[0-9-]+)G:(S-[0-9-]+)D:P(.*)$`)

func parseRights(s string) (uint32, bool) {
	if strings.HasPrefix(s, "0x") {
		v, err := strconv.ParseUint(s[2:], 16, 32)
		return uint32(v), err == nil
	}
	var mask uint32
	for len(s) >= 2 {
		switch s[:2] {
		case "FR":
			mask |= fileRead
		case "FW":
			mask |= fileWrite
		case "FX":
			mask |= fileExecute
		default:
			return 0, false
		}
		s = s[2:]
	}
	return mask, s == ""
}

func (m *sidMap) decode(s string, dir bool) (*internal.Ownership, fs.FileMode, error) {
	// Azure can render an absent auditing ACL explicitly on Get Permission.
	p := descriptorParts.FindStringSubmatch(strings.TrimSuffix(s, "S:NO_ACCESS_CONTROL"))
	if p == nil {
		return nil, 0, syscall.EOPNOTSUPP
	}
	uid, uok := m.users.bySID[p[1]]
	gid, gok := m.groups.bySID[p[2]]
	if !uok || !gok {
		return nil, 0, syscall.EACCES
	}
	var mode, seen fs.FileMode
	for rest := p[3]; rest != ""; {
		ace, tail, ok := strings.Cut(rest, ")")
		f := strings.Split(ace, ";")
		if !ok || len(f) != 6 || f[0] != "(A" || f[1] != "" || f[3] != "" || f[4] != "" {
			return nil, 0, syscall.EOPNOTSUPP
		}
		rest = tail
		var shift uint
		switch f[5] {
		case p[1]:
			shift = 6
		case p[2]:
			shift = 3
		case "WD", "S-1-1-0":
		default:
			return nil, 0, syscall.EOPNOTSUPP
		}
		mask, ok := parseRights(f[2])
		if !ok || mask == 0 || seen&(1<<shift) != 0 {
			return nil, 0, syscall.EOPNOTSUPP
		}
		var bits fs.FileMode
		for bits = 1; bits <= 7 && accessMask(bits, dir) != mask; bits++ {
		}
		if bits > 7 {
			return nil, 0, syscall.EOPNOTSUPP
		}
		seen |= 1 << shift
		mode |= bits << shift
	}
	if !representable(mode, dir) {
		return nil, 0, syscall.EOPNOTSUPP
	}
	return &internal.Ownership{UID: uid, GID: gid}, mode, nil
}

func (b *backend) getPermission(key *string, dir bool) (*internal.Ownership, fs.FileMode, error) {
	if key == nil || *key == "" {
		return nil, 0, errors.New("FileREST missing permission key")
	}
	p, err := b.share.GetPermission(context.Background(), *key, nil)
	if err != nil {
		return nil, 0, serviceError(err)
	}
	return b.ids.decode(val(p.Permission), dir)
}

func (b *backend) creationACL(owner *internal.Ownership, mode fs.FileMode, dir bool) (*file.Permissions, error) {
	sddl, err := b.ids.encode(owner, mode, dir)
	if err != nil {
		return nil, err
	}
	return &file.Permissions{Permission: &sddl}, nil
}
