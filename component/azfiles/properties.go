// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azfiles

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"syscall"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/directory"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/file"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/fileerror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/lease"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/Azure/azure-storage-fuse/v2/internal/handlemap"
)

type changePermissions func(*internal.Ownership, fs.FileMode) (*internal.Ownership, fs.FileMode)

// Linux may send even an fd-based setattr without FUSE_FATTR_FH. A path
// reused while an older descriptor is open is then ambiguous: refuse both
// forms of setattr instead of modifying the replacement.
func (b *backend) trackOpen(s *openedFile, delta int) {
	b.openMu.Lock()
	defer b.openMu.Unlock()
	if delta > 0 {
		if b.openFiles == nil {
			b.openFiles = make(map[string]map[*openedFile]struct{})
		}
		s.binding = s.client.URL()
		if b.openFiles[s.binding] == nil {
			b.openFiles[s.binding] = make(map[*openedFile]struct{})
		}
		b.openFiles[s.binding][s] = struct{}{}
	} else {
		delete(b.openFiles[s.binding], s)
		if len(b.openFiles[s.binding]) == 0 {
			delete(b.openFiles, s.binding)
		}
	}
}

func (b *backend) checkBinding(key, id string) (*openedFile, error) {
	b.openMu.Lock()
	defer b.openMu.Unlock()
	var match *openedFile
	for s := range b.openFiles[key] {
		if s.id != id {
			return nil, syscall.ESTALE
		}
		match = s
	}
	return match, nil
}

func (b *backend) ambiguousPath(key, id string) bool {
	_, err := b.checkBinding(key, id)
	return err != nil
}

func (b *backend) moveBindings(src, dst string, directory bool) {
	if src == dst {
		return
	}
	b.openMu.Lock()
	defer b.openMu.Unlock()
	for name, files := range b.openFiles {
		if name != src && (!directory || !strings.HasPrefix(name, src+"/")) {
			continue
		}
		to := dst + name[len(src):]
		if b.openFiles[to] == nil {
			b.openFiles[to] = make(map[*openedFile]struct{})
		}
		for s := range files {
			s.binding = to
			b.openFiles[to][s] = struct{}{}
		}
		delete(b.openFiles, name)
	}
}

func (b *backend) permissionUpdate(key *string, dir bool, change changePermissions) (*file.Permissions, error) {
	if change == nil {
		return nil, nil
	}
	owner, mode, err := b.getPermission(key, dir)
	if err != nil {
		return nil, err
	}
	owner, mode = change(owner, mode)
	return b.creationACL(owner, mode, dir)
}

func (b *backend) Chmod(o internal.ChmodOptions) error {
	if b.ids == nil {
		return syscall.EOPNOTSUPP
	}
	return b.setProperties(o.Name, o.Handle, nil, func(owner *internal.Ownership, _ fs.FileMode) (*internal.Ownership, fs.FileMode) {
		return owner, o.Mode
	})
}

func (b *backend) Chown(o internal.ChownOptions) error {
	if b.ids == nil {
		return syscall.EOPNOTSUPP
	}
	return b.setProperties(o.Name, o.Handle, nil, func(owner *internal.Ownership, mode fs.FileMode) (*internal.Ownership, fs.FileMode) {
		if o.Owner != -1 {
			owner.UID = uint32(o.Owner)
		}
		if o.Group != -1 {
			owner.GID = uint32(o.Group)
		}
		return owner, mode
	})
}

func (b *backend) SetMtime(o internal.SetMtimeOptions) error {
	if year := o.Mtime.UTC().Year(); year < 1601 || year > 9999 {
		return syscall.EINVAL
	}
	return b.setProperties(o.Name, o.Handle, &o.Mtime, nil)
}

func (b *backend) setProperties(name string, h *handlemap.Handle, mtime *time.Time, change changePermissions) error {
	if name != "" && !validName(name) {
		return syscall.EINVAL
	}
	b.propertiesMu.Lock()
	defer b.propertiesMu.Unlock()
	ctx := context.Background()
	p := &file.SMBProperties{LastWriteTime: mtime}
	if h != nil {
		h.Lock()
		defer h.Unlock()
		s, err := state(h)
		if err != nil {
			return err
		}
		return b.setFileProperties(s, p, change)
	}
	if name != "" {
		f := b.file(name)
		props, err := f.GetProperties(ctx, nil)
		if (err == nil || fileerror.HasCode(err, fileerror.ResourceTypeMismatch, fileerror.ResourceNotFound)) && b.ambiguousPath(f.URL(), val(props.ID)) {
			return syscall.ESTALE
		}
		if err == nil && !strings.Contains(val(props.FileAttributes), "Directory") {
			if val(props.ID) == "" {
				return errors.New("FileREST missing file ID")
			}
			return b.setFileProperties(&openedFile{client: f, id: *props.ID}, p, change)
		}
		if err != nil && !fileerror.HasCode(err, fileerror.ResourceTypeMismatch, fileerror.ResourceNotFound) {
			return serviceError(err)
		}
	}
	d := b.dir(name)
	var acl *file.Permissions
	if change != nil {
		props, err := d.GetProperties(ctx, nil)
		if err != nil {
			return serviceError(err)
		}
		acl, err = b.permissionUpdate(props.FilePermissionKey, true, change)
		if err != nil {
			return err
		}
	}
	_, err := d.SetProperties(ctx, &directory.SetPropertiesOptions{FileSMBProperties: p, FilePermissions: acl})
	return serviceError(err)
}

// Borrow only for lease-conditioned requests; the opener retains ownership.
func (b *backend) localLease(path string) (l *lease.FileClient) {
	if b.writeMode == leasePerWrite {
		// In this mode leases belong to individual operations, never to an open handle.
		return nil
	}
	b.leases.Range(func(k, url any) bool {
		if url == path {
			l = k.(*lease.FileClient)
			return false
		}
		return true
	})
	return l
}

func (b *backend) setFileProperties(s *openedFile, p *file.SMBProperties, change changePermissions) error {
	l := s.lease
	if l == nil {
		l = b.localLease(s.client.URL())
	}
	update := func(l *lease.FileClient) error {
		ctx := context.Background()
		props, err := s.client.GetProperties(ctx, &file.GetPropertiesOptions{LeaseAccessConditions: conditions(l)})
		if err != nil {
			return serviceError(err)
		}
		if s.id == "" || val(props.ID) != s.id {
			return syscall.ESTALE
		}
		acl, err := b.permissionUpdate(props.FilePermissionKey, false, change)
		if err != nil {
			return err
		}
		// Set File Properties clears omitted HTTP headers. Copy them under the
		// same lease; do not send a content length (that would resize the file).
		_, err = s.client.SetHTTPHeaders(ctx, &file.SetHTTPHeadersOptions{
			SMBProperties: p, Permissions: acl, LeaseAccessConditions: conditions(l),
			HTTPHeaders: &file.HTTPHeaders{CacheControl: props.CacheControl, ContentDisposition: props.ContentDisposition,
				ContentEncoding: props.ContentEncoding, ContentLanguage: props.ContentLanguage, ContentMD5: props.ContentMD5, ContentType: props.ContentType},
		})
		return serviceError(err)
	}
	if l != nil {
		return update(l)
	}
	return b.withWriter(s, update)
}
