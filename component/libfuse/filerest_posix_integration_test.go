//go:build integration && !fuse2

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package libfuse

import (
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/Azure/azure-storage-fuse/v2/internal/handlemap"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

type posixBackend struct {
	internal.BaseComponent
	mu    sync.Mutex
	attrs map[string]internal.ObjAttr
}

func (*posixBackend) MappedPermissions() bool { return true }

func (b *posixBackend) GetAttr(o internal.GetAttrOptions) (*internal.ObjAttr, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	a, ok := b.attrs[o.Name]
	if !ok {
		return nil, syscall.ENOENT
	}
	return &a, nil
}

func (b *posixBackend) SetMtime(o internal.SetMtimeOptions) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	a, ok := b.attrs[o.Name]
	if !ok {
		return syscall.ENOENT
	}
	a.Mtime = o.Mtime.Truncate(100 * time.Nanosecond)
	b.attrs[o.Name] = a
	return nil
}

func (b *posixBackend) CreateFile(o internal.CreateFileOptions) (*handlemap.Handle, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.attrs[o.Name] = internal.ObjAttr{Name: o.Name, Owner: o.Owner, Mode: o.Mode}
	return handlemap.NewHandle(o.Name), nil
}

func (*posixBackend) OpenFile(o internal.OpenFileOptions) (*handlemap.Handle, error) {
	return handlemap.NewHandle(o.Name), nil
}

func (b *posixBackend) Chmod(o internal.ChmodOptions) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.attrs[o.Name]
	a.Mode = o.Mode
	b.attrs[o.Name] = a
	return nil
}

func (b *posixBackend) Chown(o internal.ChownOptions) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.attrs[o.Name]
	owner := *a.Owner
	if o.Owner != -1 {
		owner.UID = uint32(o.Owner)
	}
	if o.Group != -1 {
		owner.GID = uint32(o.Group)
	}
	a.Owner = &owner
	b.attrs[o.Name] = a
	return nil
}

func TestFileRESTPosixMount(t *testing.T) {
	uid, gid := uint32(os.Getuid()), uint32(os.Getgid())
	b := &posixBackend{attrs: map[string]internal.ObjAttr{
		"":      {Flags: internal.NewDirBitMap(), Mode: 0777, Owner: &internal.Ownership{UID: uid, GID: gid}},
		"other": {Name: "other", Mode: 0600, Owner: &internal.Ownership{UID: uid + 1, GID: gid + 1}},
	}}
	b.SetName("azfiles")
	cfg := ""
	if uid == 0 {
		cfg = "allow-other: true\n"
	}
	h := newIntegrationHarness(t, b, cfg)
	h.start(t)
	defer h.stop(t)
	name := filepath.Join(h.MountDir, "private")
	f, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR, 0600)
	require.NoError(t, err)
	defer f.Close()
	info, err := f.Stat()
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	require.Equal(t, uid, info.Sys().(*syscall.Stat_t).Uid)
	require.Equal(t, gid, info.Sys().(*syscall.Stat_t).Gid)

	omit := unix.Timespec{Nsec: unix.UTIME_OMIT}
	mt := unix.Timespec{Sec: 1650000000, Nsec: 654321700}
	require.NoError(t, unix.UtimesNanoAt(unix.AT_FDCWD, name, []unix.Timespec{omit, mt}, 0))
	info, err = f.Stat()
	require.NoError(t, err)
	require.Equal(t, time.Unix(mt.Unix()).UnixNano(), info.ModTime().UnixNano())
	newTime := unix.Timespec{Sec: mt.Sec + 1, Nsec: 100}
	require.ErrorIs(t, unix.UtimesNanoAt(unix.AT_FDCWD, name, []unix.Timespec{newTime, newTime}, 0), syscall.EOPNOTSUPP)
	info, err = os.Stat(name)
	require.NoError(t, err)
	require.Equal(t, time.Unix(mt.Unix()).UnixNano(), info.ModTime().UnixNano())
	require.NoError(t, unix.UtimesNanoAt(int(f.Fd()), "", []unix.Timespec{omit, newTime}, unix.AT_EMPTY_PATH))
	info, err = f.Stat()
	require.NoError(t, err)
	require.Equal(t, time.Unix(newTime.Unix()).UnixNano(), info.ModTime().UnixNano())
	require.NoError(t, f.Chmod(0400))
	info, err = os.Stat(name)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0400), info.Mode().Perm())

	if uid != 0 {
		_, err = os.Open(filepath.Join(h.MountDir, "other"))
		require.ErrorIs(t, err, syscall.EACCES)
	} else {
		cmd := exec.Command("cat", "--", name)
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
		cmd.Env = append(os.Environ(), "LC_ALL=C")
		out, err := cmd.CombinedOutput()
		require.Error(t, err)
		require.Contains(t, string(out), "Permission denied")
		require.NoError(t, f.Chown(65534, -1))
		info, err = f.Stat()
		require.NoError(t, err)
		require.EqualValues(t, 65534, info.Sys().(*syscall.Stat_t).Uid)
		require.Equal(t, gid, info.Sys().(*syscall.Stat_t).Gid)
		cmd = exec.Command("cat", "--", name)
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
		require.NoError(t, cmd.Run())
	}
}
