// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azfiles

import (
	"bytes"
	"context"
	"crypto/md5" // CIFS Minshall+French file format, not authentication.
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"syscall"

	"github.com/Azure/azure-storage-fuse/v2/internal"
)

const (
	mfMaxTarget = 1024
	mfHeader    = 43 // "XSym\n", four decimal digits and LF, 32 hex digits and LF
	mfSize      = mfHeader + mfMaxTarget
)

func mfChecksum(target []byte) (string, error) {
	h := md5.New()
	if _, err := h.Write(target); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func encodeMF(target string) ([]byte, error) {
	if len(target) > mfMaxTarget {
		return nil, syscall.ENAMETOOLONG
	}
	if target == "" || strings.IndexByte(target, 0) >= 0 {
		return nil, syscall.EINVAL
	}
	sum, err := mfChecksum([]byte(target))
	if err != nil {
		return nil, err
	}
	buf := bytes.Repeat([]byte{' '}, mfSize)
	copy(buf, fmt.Sprintf("XSym\n%04d\n%s\n", len(target), sum))
	end := mfHeader + copy(buf[mfHeader:], target)
	if end < mfSize {
		buf[end] = '\n'
	}
	return buf, nil
}

// An empty target denotes an ordinary file. CIFS ignores padding after the target.
func decodeMF(buf []byte) (string, error) {
	if len(buf) != mfSize || string(buf[:5]) != "XSym\n" || buf[9] != '\n' || buf[42] != '\n' {
		return "", nil
	}
	n := 0
	for _, c := range buf[5:9] {
		if c < '0' || c > '9' {
			return "", nil
		}
		n = n*10 + int(c-'0')
	}
	if n == 0 || n > mfMaxTarget {
		return "", nil
	}
	target := buf[mfHeader : mfHeader+n]
	if bytes.IndexByte(target, 0) >= 0 {
		return "", nil
	}
	sum, err := mfChecksum(target)
	if err != nil || string(buf[10:42]) != sum {
		return "", err
	}
	return string(target), nil
}

// Use attributes, ACL key and content from the same GET: the name may have
// been replaced since the HEAD or listing that identified this candidate.
func (b *backend) loadMF(name string) (*internal.ObjAttr, *string, string, error) {
	p, err := b.file(name).DownloadStream(context.Background(), nil)
	if err != nil {
		return nil, nil, "", serviceError(err)
	}
	defer p.Body.Close()
	if p.ContentLength == nil || *p.ContentLength < 0 {
		return nil, nil, "", errors.New("FileREST download missing file length")
	}
	a := attr(name, false, *p.ContentLength, p.FileLastWriteTime, p.FileCreationTime, p.FileChangeTime)
	a.Inode, err = inode(val(p.ID))
	if err != nil {
		return nil, nil, "", err
	}
	var target string
	if a.Size == mfSize {
		var buf [mfSize]byte
		if _, err = io.ReadFull(p.Body, buf[:]); err != nil {
			return nil, nil, "", err
		}
		target, err = decodeMF(buf[:])
		if err != nil {
			return nil, nil, "", err
		}
		if target != "" {
			a.Flags.Set(internal.PropFlagSymlink)
			a.Flags.Clear(internal.PropFlagModeDefault)
			a.Mode, a.Size = 0777, int64(len(target))
		}
	}
	return a, p.FilePermissionKey, target, nil
}

func (b *backend) CreateLink(o internal.CreateLinkOptions) error {
	if !b.mfsymlinks {
		return syscall.EOPNOTSUPP
	}
	buf, err := encodeMF(o.Target)
	if err != nil {
		return err
	}
	// Linux displays 0777 on the link, but other users must not be able to
	// redirect it by overwriting its marker through an ordinary SMB client.
	_, err = b.create(internal.CreateFileOptions{Name: o.Name, Mode: 0644, Owner: o.Owner}, buf)
	return err
}

func (b *backend) ReadLink(o internal.ReadLinkOptions) (string, error) {
	if !b.mfsymlinks {
		return "", syscall.EOPNOTSUPP
	}
	if !validName(o.Name) {
		return "", syscall.EINVAL
	}
	_, key, target, err := b.loadMF(o.Name)
	if err != nil {
		return "", err
	}
	if target == "" {
		return "", syscall.EINVAL
	}
	if b.ids != nil {
		if _, _, err := b.getPermission(key, false); err != nil {
			return "", err
		}
	}
	return target, nil
}
