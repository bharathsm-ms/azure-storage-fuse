// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azfiles

import (
	"context"
	"errors"
	"math"
	"syscall"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/file"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/lease"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/Azure/azure-storage-fuse/v2/internal/handlemap"
	"golang.org/x/sys/unix"
)

var _ internal.SparseFiles = (*backend)(nil)

func (b *backend) PunchHole(h *handlemap.Handle, offset, length int64) error {
	if h == nil {
		return syscall.EBADF
	}
	if offset < 0 || length <= 0 || length > math.MaxInt64-offset {
		return syscall.EINVAL
	}
	h.Lock()
	defer h.Unlock()
	s, err := state(h)
	if err != nil {
		return err
	}
	if s.flags&syscall.O_ACCMODE == syscall.O_RDONLY {
		return syscall.EBADF
	}
	return b.withWriter(s, func(l *lease.FileClient) error {
		size, err := s.size(l)
		if err != nil || offset >= size {
			return err
		}
		// Clear zeros partial 512-byte sectors and deallocates the interior.
		// Never round outwards or resize the file to cover the request.
		_, err = s.client.ClearRange(context.Background(), file.HTTPRange{Offset: offset, Count: min(length, size-offset)}, &file.ClearRangeOptions{LeaseAccessConditions: conditions(l)})
		return serviceError(err)
	})
}

func (b *backend) SeekExtent(h *handlemap.Handle, offset int64, whence int) (int64, error) {
	if h == nil {
		return 0, syscall.EBADF
	}
	if offset < 0 || (whence != unix.SEEK_DATA && whence != unix.SEEK_HOLE) {
		return 0, syscall.EINVAL
	}
	h.RLock()
	defer h.RUnlock()
	s, err := state(h)
	if err != nil {
		return 0, err
	}
	ctx := context.Background()
	cond := conditions(s.lease)
	p, err := s.client.GetProperties(ctx, &file.GetPropertiesOptions{LeaseAccessConditions: cond})
	if err != nil {
		return 0, serviceError(err)
	}
	if s.id != val(p.ID) {
		return 0, syscall.ESTALE
	}
	if p.ContentLength == nil || *p.ContentLength < 0 || p.ETag == nil {
		return 0, errors.New("FileREST seek missing length or ETag")
	}
	size := *p.ContentLength
	if offset >= size {
		return 0, syscall.ENXIO
	}
	for offset < size {
		// Bound XML response size even for highly fragmented files.
		start := offset &^ 511
		end := start + min(size-start, 64<<20)
		r, err := s.client.GetRangeList(ctx, &file.GetRangeListOptions{Range: file.HTTPRange{Offset: start, Count: end - start}, LeaseAccessConditions: cond})
		if err != nil {
			return 0, serviceError(err)
		}
		if r.ETag == nil || r.FileContentLength == nil {
			return 0, errors.New("FileREST range list missing length or ETag")
		}
		if *r.ETag != *p.ETag || *r.FileContentLength != size {
			return 0, syscall.EAGAIN
		}
		for _, data := range r.Ranges {
			if data == nil || data.Start == nil || data.End == nil || *data.Start < 0 || *data.Start >= end || *data.End < *data.Start {
				return 0, errors.New("FileREST invalid allocated range")
			}
			if *data.End < offset {
				continue
			}
			if whence == unix.SEEK_DATA {
				return max(*data.Start, offset), nil
			}
			if *data.Start > offset {
				return offset, nil
			}
			offset = min(*data.End, end-1) + 1
		}
		if whence == unix.SEEK_HOLE && offset < end {
			return offset, nil
		}
		offset = end
	}
	if whence == unix.SEEK_HOLE {
		return size, nil
	}
	return 0, syscall.ENXIO
}
