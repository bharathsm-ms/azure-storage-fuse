// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azfiles

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"sync"
	"syscall"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/streaming"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/directory"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/file"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/fileerror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/lease"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/Azure/azure-storage-fuse/v2/internal/handlemap"
)

type openedFile struct {
	byID    func() (*file.Client, error)
	client  *file.Client
	lease   *lease.FileClient
	id      string
	binding string // current namespace URL as observed by this mount; protected by openMu
	flags   int
}

func conditions(l *lease.FileClient) *file.LeaseAccessConditions {
	if l == nil {
		return nil
	}
	return &file.LeaseAccessConditions{LeaseID: l.LeaseID()}
}

func ambiguous(err error) bool {
	var r *azcore.ResponseError
	return !errors.As(err, &r) || r.StatusCode >= 500 || r.StatusCode == 408
}

func (b *backend) acquire(f *file.Client) (*lease.FileClient, error) {
	l, err := lease.NewFileClient(f, nil)
	if err != nil {
		return nil, err
	}
	_, err = l.Acquire(context.Background(), nil)
	if err != nil {
		if ambiguous(err) {
			// A lost response doesn't tell us whether the proposed ID owns the lease.
			b.leases.Store(l, f.URL())
			return nil, errors.Join(serviceError(err), b.release(l))
		}
		return nil, serviceError(err)
	}
	b.leases.Store(l, f.URL())
	return l, nil
}

func (b *backend) release(l *lease.FileClient) error {
	if l == nil {
		return nil
	}
	_, err := l.Release(context.Background(), nil)
	if err == nil || fileerror.HasCode(err, fileerror.ResourceNotFound, "LeaseNotPresentWithLeaseOperation", "LeaseIdMismatchWithLeaseOperation", "LeaseIdMismatch") {
		b.leases.Delete(l)
	}
	return serviceError(err)
}

func (s *openedFile) size(l *lease.FileClient) (int64, error) {
	p, err := s.client.GetProperties(context.Background(), &file.GetPropertiesOptions{LeaseAccessConditions: conditions(l)})
	if err != nil {
		return 0, serviceError(err)
	}
	if p.ID == nil || *p.ID == "" || p.ContentLength == nil {
		return 0, errors.New("FileREST properties missing file ID or length")
	}
	if s.id == "" {
		s.id = *p.ID
	} else if s.id != *p.ID {
		return 0, syscall.ESTALE
	}
	return *p.ContentLength, nil
}

func (b *backend) open(name string, flags int, l *lease.FileClient, expectedID string) (h *handlemap.Handle, err error) {
	b.namespaceMu.RLock()
	defer b.namespaceMu.RUnlock()
	s := &openedFile{client: b.file(name), flags: flags, lease: l, id: expectedID}
	defer func() {
		if err != nil && s.lease != nil {
			err = errors.Join(err, b.release(s.lease))
		}
	}()
	writable := flags&syscall.O_ACCMODE != syscall.O_RDONLY
	if b.writeMode != exclusive && flags&syscall.O_APPEND != 0 {
		return nil, syscall.EOPNOTSUPP
	}
	if writable && b.writeMode == exclusive && s.lease == nil {
		s.lease, err = b.acquire(s.client)
		if err != nil {
			return nil, err
		}
	}
	size, err := s.size(s.lease)
	if err != nil {
		return nil, err
	}
	s.byID = sync.OnceValues(func() (*file.Client, error) {
		if _, e := inode(s.id); e != nil {
			return nil, e
		}
		return b.fileByID(s.id)
	})
	h = handlemap.NewHandle(name)
	h.Size = size
	h.SetValue(compName, s)
	if flags&syscall.O_TRUNC != 0 {
		if err = b.TruncateFile(internal.TruncateFileOptions{Handle: h, Name: name, NewSize: 0}); err != nil {
			return nil, err
		}
	}
	if (b.writeMode != exclusive || !writable) && s.lease != nil {
		err = b.release(s.lease)
		s.lease = nil
		if err != nil {
			return nil, err
		}
	}
	b.trackOpen(s, 1)
	return h, nil
}

func (b *backend) OpenFile(o internal.OpenFileOptions) (*handlemap.Handle, error) {
	if !validName(o.Name) {
		return nil, syscall.EINVAL
	}
	return b.open(o.Name, o.Flags, nil, "")
}

var errOpenWinner = fmt.Errorf("destination won create race: %w", syscall.EEXIST)

func (b *backend) CreateFile(o internal.CreateFileOptions) (*handlemap.Handle, error) {
	h, err := b.create(o, nil)
	// Only the no-replace rename colliding, with *successful* staging cleanup,
	// permits this retry. A joined cleanup error must reach the caller.
	if err != errOpenWinner {
		return h, err
	}
	a, err := b.GetAttr(internal.GetAttrOptions{Name: o.Name})
	if err != nil {
		return nil, err
	}
	if a.IsDir() {
		return nil, syscall.EISDIR
	}
	if a.IsSymlink() {
		if o.Flags&syscall.O_NOFOLLOW != 0 {
			return nil, syscall.ELOOP
		}
		return nil, syscall.EAGAIN // retry pathname resolution in the kernel
	}
	// The kernel checked the parent for creation, not the winner for open.
	if b.ids != nil && !allowsOpen(a, o) {
		return nil, syscall.EACCES
	}
	return b.open(o.Name, o.Flags, nil, strconv.FormatUint(a.Inode, 10))
}

func allowsOpen(a *internal.ObjAttr, o internal.CreateFileOptions) bool {
	if o.Owner == nil || a.Owner == nil {
		return false
	}
	bits := a.Mode
	if o.Owner.UID == a.Owner.UID {
		bits >>= 6
	} else if o.Owner.GID == a.Owner.GID || slices.Contains(o.Groups, a.Owner.GID) {
		bits >>= 3
	}
	read := o.Flags&syscall.O_ACCMODE != syscall.O_WRONLY
	write := o.Flags&syscall.O_ACCMODE != syscall.O_RDONLY || o.Flags&syscall.O_TRUNC != 0
	return (!read || bits&4 != 0) && (!write || bits&2 != 0)
}

func (b *backend) create(o internal.CreateFileOptions, marker []byte) (h *handlemap.Handle, err error) {
	if !validName(o.Name) {
		return nil, syscall.EINVAL
	}
	if b.writeMode != exclusive && o.Flags&syscall.O_APPEND != 0 {
		return nil, syscall.EOPNOTSUPP
	}
	ctx := context.Background()
	// Create File replaces existing data. Reserve a fresh directory, then publish
	// its leased file with a single server-side, no-replace rename.
	var stageOpts *directory.CreateOptions
	var fileOpts *file.CreateOptions
	if b.ids != nil {
		acl, err := b.creationACL(o.Owner, o.Mode, false)
		if err != nil {
			return nil, err
		}
		private, err := b.creationACL(o.Owner, 0700, true)
		if err != nil {
			return nil, err
		}
		stageOpts = &directory.CreateOptions{FilePermissions: private, FilePropertySemantics: to.Ptr(directory.FilePropertySemanticsRestore)}
		fileOpts = &file.CreateOptions{Permissions: acl, FilePropertySemantics: to.Ptr(file.FilePropertySemanticsRestore)}
	}
	tmp := b.dir(path.Join(path.Dir(o.Name), ".filefuse-"+rand.Text()))
	if _, err = tmp.Create(ctx, stageOpts); err != nil {
		return nil, serviceError(err)
	}
	defer func() {
		_, cleanup := tmp.Delete(ctx, nil)
		if cleanup != nil {
			if h != nil {
				err = errors.Join(err, b.ReleaseFile(internal.ReleaseFileOptions{Handle: h}))
				h = nil
			}
			err = errors.Join(err, fmt.Errorf("remove staging directory %s: %w", tmp.URL(), serviceError(cleanup)))
		}
	}()
	f := tmp.NewFileClient("new")
	if _, err = f.Create(ctx, int64(len(marker)), fileOpts); err != nil {
		return nil, serviceError(err)
	}
	l, err := b.acquire(f)
	if err != nil {
		_, cleanup := f.Delete(ctx, nil)
		return nil, errors.Join(err, serviceError(cleanup))
	}
	dstLease, err := lease.NewFileClient(b.file(o.Name), &lease.FileClientOptions{LeaseID: l.LeaseID()})
	if err == nil && marker != nil {
		_, err = f.UploadRange(ctx, 0, streaming.NopCloser(bytes.NewReader(marker)), &file.UploadRangeOptions{LeaseAccessConditions: conditions(l)})
	}
	renameAttempted := err == nil
	if err == nil {
		rename := &file.RenameOptions{SourceLeaseAccessConditions: &file.SourceLeaseAccessConditions{SourceLeaseID: l.LeaseID()}}
		if fileOpts != nil {
			rename.Permissions = fileOpts.Permissions
		}
		_, err = f.Rename(ctx, o.Name, rename)
	}
	if err != nil {
		if renameAttempted && ambiguous(err) {
			// Rename may already have published the file. Only release our
			// own lease at the destination; never delete the destination.
			b.leases.Store(dstLease, b.file(o.Name).URL())
			err = errors.Join(serviceError(err), b.release(dstLease))
		}
		_, cleanup := f.Delete(ctx, &file.DeleteOptions{LeaseAccessConditions: conditions(l)})
		if cleanup == nil || fileerror.HasCode(cleanup, fileerror.ResourceNotFound) {
			b.leases.Delete(l)
			if renameAttempted && marker == nil && o.Flags&(syscall.O_CREAT|syscall.O_EXCL) == syscall.O_CREAT && errors.Is(serviceError(err), syscall.EEXIST) {
				return nil, errOpenWinner
			}
			return nil, serviceError(err)
		}
		return nil, errors.Join(serviceError(err), serviceError(cleanup))
	}
	b.leases.Store(dstLease, b.file(o.Name).URL())
	b.leases.Delete(l)
	if marker != nil {
		return nil, b.release(dstLease)
	}
	return b.open(o.Name, o.Flags, dstLease, "")
}

func state(h *handlemap.Handle) (*openedFile, error) {
	v, _ := h.GetValue(compName)
	s, ok := v.(*openedFile)
	if !ok {
		return nil, syscall.EBADF
	}
	return s, nil
}

func (b *backend) ReleaseFile(o internal.ReleaseFileOptions) error {
	h := o.Handle
	if h == nil {
		return syscall.EBADF
	}
	h.Lock()
	defer h.Unlock()
	s, err := state(h)
	if err != nil {
		return err
	}
	h.RemoveValue(compName)
	b.trackOpen(s, -1)
	return b.release(s.lease)
}

func (b *backend) Stop() error {
	var err error
	b.leases.Range(func(l, name any) bool {
		if e := b.release(l.(*lease.FileClient)); e != nil {
			err = errors.Join(err, fmt.Errorf("release lease on %s: %w", name, e))
		}
		return true
	})
	return err
}

func (b *backend) ReadInBuffer(o *internal.ReadInBufferOptions) (int, error) {
	if o.Handle == nil {
		return 0, syscall.EBADF
	}
	if o.Offset < 0 {
		return 0, syscall.EINVAL
	}
	if len(o.Data) == 0 {
		return 0, nil
	}
	o.Handle.RLock()
	defer o.Handle.RUnlock()
	s, err := state(o.Handle)
	if err != nil {
		return 0, err
	}
	if s.flags&syscall.O_ACCMODE == syscall.O_WRONLY {
		return 0, syscall.EBADF
	}
	p, err := s.client.DownloadStream(context.Background(), &file.DownloadStreamOptions{Range: file.HTTPRange{Offset: o.Offset, Count: int64(len(o.Data))}, LeaseAccessConditions: conditions(s.lease)})
	if fileerror.HasCode(err, fileerror.InvalidRange) {
		// A replacement may be shorter than the original. Don't report a
		// clean EOF from the replacement to an older open handle.
		if _, e := s.size(s.lease); e != nil {
			return 0, e
		}
		return 0, io.EOF
	}
	if err != nil {
		return 0, serviceError(err)
	}
	defer p.Body.Close()
	if p.ID == nil || *p.ID != s.id {
		return 0, syscall.ESTALE
	}
	if p.ContentLength == nil || *p.ContentLength < 0 || *p.ContentLength > int64(len(o.Data)) {
		return 0, errors.New("invalid FileREST range response length")
	}
	return io.ReadFull(p.Body, o.Data[:*p.ContentLength])
}

func (b *backend) withWriter(s *openedFile, fn func(*lease.FileClient) error) error {
	if s.lease != nil {
		return fn(s.lease)
	}
	l, err := b.acquire(s.client)
	if err != nil {
		return err
	}
	err = fn(l)
	return errors.Join(err, b.release(l))
}

func resize(f *file.Client, size int64, l *lease.FileClient) error {
	_, err := f.Resize(context.Background(), size, &file.ResizeOptions{LeaseAccessConditions: conditions(l)})
	return serviceError(err)
}

func (b *backend) WriteFile(o *internal.WriteFileOptions) (int, error) {
	h := o.Handle
	if h == nil {
		return 0, syscall.EBADF
	}
	h.Lock()
	defer h.Unlock()
	s, err := state(h)
	if err != nil {
		return 0, err
	}
	if s.flags&syscall.O_ACCMODE == syscall.O_RDONLY {
		return 0, syscall.EBADF
	}
	if len(o.Data) == 0 {
		return 0, nil
	}
	offset := o.Offset
	maxOffset := file.MaxFileSize - int64(len(o.Data))
	if s.flags&syscall.O_APPEND == 0 {
		if offset < 0 {
			return 0, syscall.EINVAL
		}
		if offset > maxOffset {
			return 0, syscall.EFBIG
		}
	}
	n := 0
	write := func(l *lease.FileClient) error {
		for n < len(o.Data) {
			chunk := o.Data[n : n+min(file.MaxUpdateRangeBytes, len(o.Data)-n)]
			_, e := s.client.UploadRange(context.Background(), offset+int64(n), streaming.NopCloser(bytes.NewReader(chunk)), &file.UploadRangeOptions{LeaseAccessConditions: conditions(l)})
			if e != nil {
				return serviceError(e)
			}
			n += len(chunk)
		}
		return nil
	}
	if b.writeMode == sharedRange {
		size, err := s.size(nil)
		if err != nil {
			return 0, err
		}
		if offset+int64(len(o.Data)) <= size {
			err = write(nil)
			return n, err
		}
	}
	err = b.withWriter(s, func(l *lease.FileClient) error {
		// Check identity and size under the same lease used by resize and every range.
		current, e := s.size(l)
		if e != nil {
			return e
		}
		if s.flags&syscall.O_APPEND != 0 {
			offset = current
			if offset > maxOffset {
				return syscall.EFBIG
			}
		}
		end := offset + int64(len(o.Data))
		if end > current {
			if e = resize(s.client, end, l); e != nil {
				return e
			}
		}
		return write(l)
	})
	return n, err
}

func (b *backend) TruncateFile(o internal.TruncateFileOptions) error {
	if o.NewSize < 0 || o.NewSize > file.MaxFileSize {
		return syscall.EINVAL
	}
	var s *openedFile
	if h := o.Handle; h != nil {
		h.Lock()
		defer h.Unlock()
		var err error
		s, err = state(h)
		if err != nil {
			return err
		}
		if s.flags&syscall.O_ACCMODE == syscall.O_RDONLY {
			return syscall.EBADF
		}
	} else {
		if !validName(o.Name) {
			return syscall.EINVAL
		}
		s = &openedFile{client: b.file(o.Name)}
		if _, err := s.size(nil); err != nil {
			return err
		}
		if b.ambiguousPath(s.client.URL(), s.id) {
			return syscall.ESTALE
		}
		s.lease = b.localLease(s.client.URL())
	}
	return b.withWriter(s, func(l *lease.FileClient) error {
		if _, err := s.size(l); err != nil {
			return err
		}
		return resize(s.client, o.NewSize, l)
	})
}
