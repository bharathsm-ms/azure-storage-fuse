// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azfiles

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/directory"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/file"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/fileerror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/lease"
	"github.com/Azure/azure-storage-fuse/v2/internal"
)

func val[T any](p *T) (v T) {
	if p != nil {
		return *p
	}
	return v
}

func attr(name string, dir bool, size int64, modified, created, changed *time.Time) *internal.ObjAttr {
	a := &internal.ObjAttr{Name: path.Base(name), Path: name, Size: size, Mtime: val(modified), Atime: val(modified), Crtime: val(created), Ctime: val(changed)}
	a.Flags.Set(internal.PropFlagModeDefault)
	if dir {
		a.Flags.Set(internal.PropFlagIsDir)
	}
	return a
}

func (b *backend) withOwner(a *internal.ObjAttr, key *string) (*internal.ObjAttr, error) {
	if b.ids != nil {
		owner, mode, err := b.getPermission(key, a.IsDir())
		if err != nil {
			return nil, err
		}
		a.Owner = owner
		if !a.IsSymlink() {
			a.Mode = mode
		}
		a.Flags.Clear(internal.PropFlagModeDefault)
	}
	return a, nil
}

func (b *backend) attrByID(name string, s *openedFile, l *lease.FileClient) (*internal.ObjAttr, error) {
	f, err := s.byID()
	if err != nil {
		return nil, err
	}
	p, err := f.GetProperties(context.Background(), &file.GetPropertiesOptions{LeaseAccessConditions: conditions(l)})
	if fileerror.HasCode(err, fileerror.ResourceNotFound) {
		return nil, syscall.ESTALE
	}
	if err != nil {
		return nil, serviceError(err)
	}
	if val(p.ID) != s.id {
		return nil, syscall.ESTALE
	}
	a, err := fileAttr(name, p)
	if err != nil {
		return nil, err
	}
	return b.withOwner(a, p.FilePermissionKey)
}

func (b *backend) GetAttr(o internal.GetAttrOptions) (*internal.ObjAttr, error) {
	ctx := context.Background()
	if h := o.Handle; h != nil {
		h.RLock()
		defer h.RUnlock()
		s, err := state(h)
		if err != nil {
			return nil, err
		}
		return b.attrByID(o.Name, s, s.lease)
	}
	if o.Name != "" {
		if !validName(o.Name) {
			return nil, syscall.EINVAL
		}
		f := b.file(o.Name)
		p, err := f.GetProperties(ctx, nil)
		var bound *openedFile
		// Linux can send even fstat as a path-only GETATTR. A remote rename
		// then makes the callback indistinguishable from stat of the winner.
		// Fail closed rather than report either object's attributes as the other's.
		if err == nil || fileerror.HasCode(err, fileerror.ResourceNotFound, fileerror.ResourceTypeMismatch) {
			var e error
			bound, e = b.checkBinding(f.URL(), val(p.ID))
			if e != nil {
				return nil, e
			}
			if bound != nil && (!b.mfsymlinks || val(p.ContentLength) != mfSize) {
				return b.attrByID(o.Name, bound, nil)
			}
		}
		if err == nil {
			a, err := fileAttr(o.Name, p)
			if err != nil {
				return nil, err
			}
			key := p.FilePermissionKey
			if b.mfsymlinks && !a.IsDir() && a.Size == mfSize {
				expected := a.Inode
				a, key, _, err = b.loadMF(o.Name)
				if err != nil {
					return nil, err
				}
				if a.Inode != expected || (a.IsSymlink() && bound != nil) {
					return nil, syscall.ESTALE
				}
			}
			return b.withOwner(a, key)
		}
		if !fileerror.HasCode(err, fileerror.ResourceTypeMismatch, fileerror.ResourceNotFound) {
			return nil, serviceError(err)
		}
	}
	p, err := b.dir(o.Name).GetProperties(ctx, nil)
	if err != nil {
		return nil, serviceError(err)
	}
	a := attr(o.Name, true, 0, p.FileLastWriteTime, p.FileCreationTime, p.FileChangeTime)
	if o.Name == "" && val(p.ID) == "0" {
		a.Inode = 1 // SMB share root is ID zero; zero is not a usable Linux dirent inode.
	} else {
		a.Inode, err = inode(val(p.ID))
	}
	if err != nil {
		return nil, err
	}
	return b.withOwner(a, p.FilePermissionKey)
}

func inode(id string) (uint64, error) {
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil || n == 0 || strconv.FormatUint(n, 10) != id {
		return 0, errors.New("FileREST missing or invalid file ID")
	}
	return n, nil
}

func fileAttr(name string, p file.GetPropertiesResponse) (*internal.ObjAttr, error) {
	dir := strings.Contains(val(p.FileAttributes), "Directory")
	if !dir && (p.ContentLength == nil || *p.ContentLength < 0) {
		return nil, errors.New("FileREST missing or invalid file length")
	}
	a := attr(name, dir, val(p.ContentLength), p.FileLastWriteTime, p.FileCreationTime, p.FileChangeTime)
	var err error
	a.Inode, err = inode(val(p.ID))
	return a, err
}

func (b *backend) StreamDir(o internal.StreamDirOptions) ([]*internal.ObjAttr, string, error) {
	name := strings.TrimSuffix(o.Name, "/")
	if name != "" && !validName(name) {
		return nil, "", syscall.EINVAL
	}
	opts := &directory.ListFilesAndDirectoriesOptions{Include: directory.ListFilesInclude{Timestamps: true}, IncludeExtendedInfo: to.Ptr(true)}
	if o.Count > 0 {
		opts.MaxResults = to.Ptr(min(o.Count, 5000))
	}
	if o.Token != "" {
		opts.Marker = &o.Token
	}
	p, err := b.dir(name).NewListFilesAndDirectoriesPager(opts).NextPage(context.Background())
	if err != nil {
		return nil, "", serviceError(err)
	}
	if p.Segment == nil {
		return nil, "", errors.New("FileREST listing missing Entries")
	}
	var list []*internal.ObjAttr
	add := func(n, id *string, prop *directory.FileProperty, dir bool) error {
		if n == nil || *n == "" || *n == "." || *n == ".." || strings.ContainsAny(*n, "/\x00") {
			return fmt.Errorf("FileREST invalid directory entry")
		}
		if prop == nil {
			prop = &directory.FileProperty{}
		}
		a := attr(path.Join(name, *n), dir, val(prop.ContentLength), prop.LastWriteTime, prop.CreationTime, prop.ChangeTime)
		a.Inode, err = inode(val(id))
		if err != nil {
			return err
		}
		if b.mfsymlinks && !dir && a.Size == mfSize {
			a, _, _, err = b.loadMF(a.Path)
			if err != nil {
				return err
			}
		}
		list = append(list, a)
		return nil
	}
	for _, d := range p.Segment.Directories {
		if err := add(d.Name, d.ID, d.Properties, true); err != nil {
			return nil, "", err
		}
	}
	for _, f := range p.Segment.Files {
		if err := add(f.Name, f.ID, f.Properties, false); err != nil {
			return nil, "", err
		}
	}
	return list, val(p.NextMarker), nil
}

func (b *backend) ReadDir(o internal.ReadDirOptions) ([]*internal.ObjAttr, error) {
	var list []*internal.ObjAttr
	var token string
	for {
		entries, next, err := b.StreamDir(internal.StreamDirOptions{Name: o.Name, Token: token})
		if err != nil {
			return nil, err
		}
		list = append(list, entries...)
		if next == "" {
			return list, nil
		}
		token = next
	}
}

func (b *backend) CreateDir(o internal.CreateDirOptions) error {
	if !validName(o.Name) {
		return syscall.EINVAL
	}
	var opts *directory.CreateOptions
	if b.ids != nil {
		acl, err := b.creationACL(o.Owner, o.Mode, true)
		if err != nil {
			return err
		}
		opts = &directory.CreateOptions{FilePermissions: acl, FilePropertySemantics: to.Ptr(directory.FilePropertySemanticsRestore)}
	}
	_, err := b.dir(o.Name).Create(context.Background(), opts)
	return serviceError(err)
}

func (b *backend) IsDirEmpty(o internal.IsDirEmptyOptions) bool {
	entries, _, err := b.StreamDir(internal.StreamDirOptions{Name: o.Name, Count: 1})
	return err == nil && len(entries) == 0
}

func (b *backend) DeleteDir(o internal.DeleteDirOptions) error {
	if !validName(o.Name) {
		return syscall.EINVAL
	}
	_, err := b.dir(o.Name).Delete(context.Background(), nil)
	return serviceError(err)
}

func (b *backend) DeleteFile(o internal.DeleteFileOptions) error {
	if !validName(o.Name) {
		return syscall.EINVAL
	}
	_, err := b.file(o.Name).Delete(context.Background(), nil)
	return serviceError(err)
}

func (b *backend) RenameFile(o internal.RenameFileOptions) error {
	if !validName(o.Src) || !validName(o.Dst) {
		return syscall.EINVAL
	}
	b.namespaceMu.Lock()
	defer b.namespaceMu.Unlock()
	src := b.file(o.Src)
	_, err := src.Rename(context.Background(), o.Dst, &file.RenameOptions{ReplaceIfExists: to.Ptr(!o.NoReplace)})
	if err == nil {
		b.moveBindings(src.URL(), b.file(o.Dst).URL(), false)
	}
	return serviceError(err)
}

func (b *backend) RenameDir(o internal.RenameDirOptions) error {
	if !validName(o.Src) || !validName(o.Dst) {
		return syscall.EINVAL
	}
	b.namespaceMu.Lock()
	defer b.namespaceMu.Unlock()
	src := b.dir(o.Src)
	_, err := src.Rename(context.Background(), o.Dst, &directory.RenameOptions{ReplaceIfExists: to.Ptr(!o.NoReplace)})
	if err == nil {
		b.moveBindings(src.URL(), b.dir(o.Dst).URL(), true)
	}
	return serviceError(err)
}
