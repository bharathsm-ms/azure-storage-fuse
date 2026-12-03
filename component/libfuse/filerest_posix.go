// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package libfuse

// #include "libfuse_wrapper.h"
import "C"

import (
	"io/fs"
	"path"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/Azure/azure-storage-fuse/v2/internal/handlemap"
	"golang.org/x/sys/unix"
)

func callerGroups() ([]uint32, error) {
	n := C.fuse_getgroups(0, nil)
	if n < 0 {
		return nil, syscall.Errno(-n)
	}
	if n == 0 {
		return nil, nil
	}
	groups := make([]uint32, n)
	count := C.fuse_getgroups(n, (*C.gid_t)(unsafe.Pointer(&groups[0])))
	if count < 0 {
		return nil, syscall.Errno(-count)
	}
	if count > n {
		return nil, syscall.EAGAIN
	}
	return groups[:count], nil
}

func (lf *Libfuse) prependDots(dir string, entries []*internal.ObjAttr) ([]*internal.ObjAttr, error) {
	dots := []*internal.ObjAttr{{Flags: lf.lsFlags, Name: "."}, {Flags: lf.lsFlags, Name: ".."}}
	if lf.fileREST {
		dir = strings.TrimSuffix(dir, "/")
		parent := path.Dir(dir)
		if parent == "." {
			parent = ""
		}
		for i, name := range []string{dir, parent} {
			if i == 1 && dir == parent {
				dots[i].Inode = dots[0].Inode
				break
			}
			a, err := lf.NextComponent().GetAttr(internal.GetAttrOptions{Name: name})
			if err != nil {
				return nil, err
			}
			dots[i].Inode = a.Inode
		}
	}
	return append(dots, entries...), nil
}

//export filerest_lseek
func filerest_lseek(_ *C.char, off C.off_t, whence C.int, fi *C.fuse_file_info_t) C.off_t {
	_, h, ok := loadFileHandle(fi)
	if !ok {
		return -C.EBADF
	}
	s, ok := fuseFS.NextComponent().(internal.SparseFiles)
	if !ok {
		return -C.EOPNOTSUPP
	}
	n, err := s.SeekExtent(h, int64(off), int(whence))
	if err != nil {
		return -C.off_t(fuseFS.operationErrno(err))
	}
	return C.off_t(n)
}

//export filerest_fallocate
func filerest_fallocate(_ *C.char, mode C.int, off, length C.off_t, fi *C.fuse_file_info_t) C.int {
	if mode != unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE {
		return -C.EOPNOTSUPP
	}
	_, h, ok := loadFileHandle(fi)
	if !ok {
		return -C.EBADF
	}
	s, ok := fuseFS.NextComponent().(internal.SparseFiles)
	if !ok {
		return -C.EOPNOTSUPP
	}
	if err := s.PunchHole(h, int64(off), int64(length)); err != nil {
		return -C.int(fuseFS.operationErrno(err))
	}
	return 0
}

func creationIdentity(mode C.mode_t) (fs.FileMode, *internal.Ownership) {
	if !fuseFS.mappedPermissions {
		return fs.FileMode(mode), nil
	}
	ctx := C.fuse_get_context()
	return fs.FileMode(uint32(mode) & 07777 &^ uint32(ctx.umask)), &internal.Ownership{UID: uint32(ctx.uid), GID: uint32(ctx.gid)}
}

func setStatOwnershipAndTimes(attr *internal.ObjAttr, st *C.stat_t) {
	st.st_ino = C.ino_t(attr.Inode)
	if attr.Owner != nil {
		st.st_uid, st.st_gid = C.uid_t(attr.Owner.UID), C.gid_t(attr.Owner.GID)
	}
	st.st_atim.tv_nsec = C.long(attr.Atime.Nanosecond())
	st.st_mtim.tv_nsec = C.long(attr.Mtime.Nanosecond())
	st.st_ctim.tv_nsec = C.long(attr.Ctime.Nanosecond())
}

func metadataHandle(fi *C.fuse_file_info_t) (*handlemap.Handle, error) {
	if fi == nil {
		return nil, nil
	}
	if _, _, ok := loadDirHandle(fi); ok {
		// Directory handles have no persistent remote identity.
		return nil, syscall.EOPNOTSUPP
	}
	_, h, ok := loadFileHandle(fi)
	if !ok {
		return nil, syscall.EBADF
	}
	return h, nil
}

func fileRESTGetAttr(name string, fi *C.fuse_file_info_t) (*internal.ObjAttr, error) {
	opts := internal.GetAttrOptions{Name: name}
	if fuseFS.fileREST && fi != nil {
		if _, _, dir := loadDirHandle(fi); !dir {
			_, h, ok := loadFileHandle(fi)
			if !ok {
				return nil, syscall.EBADF
			}
			opts.Handle = h
		}
	}
	return fuseFS.NextComponent().GetAttr(opts)
}

func fileRESTChown(name string, uid, gid uint32, fi *C.fuse_file_info_t) C.int {
	if !fuseFS.mappedPermissions {
		return -C.EOPNOTSUPP
	}
	if !common.IsValidObjectName(name) {
		return -C.EINVAL
	}
	h, err := metadataHandle(fi)
	if err == nil {
		id := func(v uint32) int {
			if v == ^uint32(0) {
				return -1
			}
			return int(v)
		}
		err = fuseFS.NextComponent().Chown(internal.ChownOptions{Name: name, Owner: id(uid), Group: id(gid), Handle: h})
	}
	if err != nil {
		return -C.int(fuseFS.operationErrno(err))
	}
	return 0
}

func fileRESTUtimens(name string, tv *C.timespec_t, fi *C.fuse_file_info_t) C.int {
	if !common.IsValidObjectName(name) {
		return -C.EINVAL
	}
	// A null array means set both times to now. Reject any atime update
	// before issuing a REST request, including in a combined timestamp change.
	if tv == nil {
		return -C.EOPNOTSUPP
	}
	ts := unsafe.Slice(tv, 2)
	if ts[0].tv_nsec != C.UTIME_OMIT {
		return -C.EOPNOTSUPP
	}
	var mt time.Time
	switch ns := ts[1].tv_nsec; ns {
	case C.UTIME_OMIT:
		return 0
	case C.UTIME_NOW:
		mt = time.Now()
	default:
		if ns < 0 || ns >= 1e9 {
			return -C.EINVAL
		}
		mt = time.Unix(int64(ts[1].tv_sec), int64(ns))
	}
	if !fuseFS.mappedPermissions {
		uid := uint32(C.fuse_get_context().uid)
		if uid != 0 && uid != fuseFS.ownerUID {
			return -C.EPERM
		}
	}
	h, err := metadataHandle(fi)
	if err == nil {
		err = fuseFS.NextComponent().SetMtime(internal.SetMtimeOptions{Name: name, Handle: h, Mtime: mt})
	}
	if err != nil {
		return -C.int(fuseFS.operationErrno(err))
	}
	return 0
}
