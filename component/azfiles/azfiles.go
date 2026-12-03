// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azfiles

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/directory"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/file"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azfile/share"
	"github.com/Azure/azure-storage-fuse/v2/common/config"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"
)

const compName = "azfiles"

const (
	exclusive     = "exclusive"
	sharedRange   = "shared-range"
	leasePerWrite = "lease-per-write"
)

type options struct {
	Account    string            `config:"account-name" yaml:"account-name"`
	Share      string            `config:"share" yaml:"share"`
	WriteMode  string            `config:"write-mode" yaml:"write-mode"`
	MFSymlinks bool              `config:"mfsymlinks" yaml:"mfsymlinks,omitempty"`
	Users      map[string]string `config:"uid-map" yaml:"uid-map,omitempty"`
	Groups     map[string]string `config:"gid-map" yaml:"gid-map,omitempty"`
}

type backend struct {
	internal.BaseComponent
	root         *directory.Client
	share        *share.Client
	fileByID     func(string) (*file.Client, error)
	quota        uint64 // bytes
	writeMode    string
	mfsymlinks   bool
	ids          *sidMap
	propertiesMu sync.Mutex
	namespaceMu  sync.RWMutex // serialize local renames with open-file registration
	openMu       sync.Mutex
	openFiles    map[string]map[*openedFile]struct{}
	leases       sync.Map // *lease.FileClient -> path, including failed releases to retry at unmount
}

var accountName = regexp.MustCompile(`^[a-z0-9]{3,24}$`)
var shareName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)

func init() {
	config.BindPFlag(compName+".write-mode", config.AddStringFlag("azfiles-write-mode", exclusive, "Azure Files writer policy: exclusive, shared-range, or lease-per-write."))
	config.BindPFlag(compName+".mfsymlinks", config.AddBoolFlag("azfiles-mfsymlinks", false, "Recognize and create CIFS Minshall+French symbolic links on an Azure Files share."))
	internal.AddComponent(compName, func() internal.Component {
		b := &backend{}
		b.SetName(compName)
		return b
	})
}

func (b *backend) Priority() internal.ComponentPriority {
	return internal.EComponentPriority.Consumer()
}

func (b *backend) GenConfig() string {
	return "\nazfiles:\n  account-name: <storage-account>\n  share: <file-share>\n  write-mode: exclusive # exclusive, shared-range, or lease-per-write\n  mfsymlinks: false\n  # Optional: configure both uid-map and gid-map for a share with managed ACLs.\n"
}

func (b *backend) Configure(_ bool) error {
	var o options
	if err := config.UnmarshalKey(compName, &o); err != nil {
		return fmt.Errorf("azfiles: invalid configuration: %w", err)
	}
	if !accountName.MatchString(o.Account) || !shareName.MatchString(o.Share) || strings.Contains(o.Share, "--") {
		return errors.New("azfiles: expected a valid account-name and share")
	}
	switch o.WriteMode {
	case "":
		b.writeMode = exclusive
	case exclusive, sharedRange, leasePerWrite:
		b.writeMode = o.WriteMode
	default:
		return errors.New("azfiles: write-mode must be exclusive, shared-range, or lease-per-write")
	}
	ids, err := newSIDMap(o.Users, o.Groups)
	if err != nil {
		return fmt.Errorf("azfiles: %w", err)
	}
	b.ids = ids
	b.mfsymlinks = o.MFSymlinks
	if b.mfsymlinks {
		if _, err := mfChecksum(nil); err != nil {
			return fmt.Errorf("azfiles: mfsymlinks requires MD5: %w", err)
		}
	}
	key := os.Getenv("AZURE_STORAGE_KEY")
	if key == "" {
		return errors.New("azfiles: AZURE_STORAGE_KEY is required")
	}
	cred, err := share.NewSharedKeyCredential(o.Account, key)
	if err != nil {
		return errors.New("azfiles: invalid Azure Files credential")
	}
	opts := &share.ClientOptions{AllowTrailingDot: to.Ptr(true), AllowSourceTrailingDot: to.Ptr(true)}
	// Replaying a create, rename or write after an ambiguous response is unsafe.
	opts.Retry.MaxRetries = -1
	opts.Retry.TryTimeout = time.Minute
	client, err := share.NewClientWithSharedKeyCredential("https://"+o.Account+".file.core.windows.net/"+o.Share, cred, opts)
	if err != nil {
		return err
	}
	props, err := client.GetProperties(context.Background(), nil)
	if err != nil {
		return fmt.Errorf("azfiles: cannot access file share: %w", serviceError(err))
	}
	if props.EnabledProtocols != nil && !strings.EqualFold(*props.EnabledProtocols, "SMB") {
		return errors.New("azfiles: only SMB-enabled Azure Files shares are supported")
	}
	b.root = client.NewRootDirectoryClient()
	b.share = client
	b.fileByID = func(id string) (*file.Client, error) {
		return file.NewClientWithSharedKeyCredential(client.URL()+"?fileid="+id, cred, (*file.ClientOptions)(opts))
	}
	if b.ids != nil {
		if _, err := b.GetAttr(internal.GetAttrOptions{}); err != nil {
			return fmt.Errorf("azfiles: mapped permissions require a readable, representable share root ACL: %w", err)
		}
	}
	b.quota = uint64(val(props.Quota)) << 30
	log.Crit("AzFiles::Configure : account %s, share %s, write-mode %s, mapped permissions %t, mfsymlinks %t", o.Account, o.Share, b.writeMode, b.ids != nil, b.mfsymlinks)
	return nil
}

// Keep service error detail without including an SDK dump of requests or responses.
func serviceError(err error) error {
	var r *azcore.ResponseError
	if !errors.As(err, &r) {
		return err
	}
	var cause syscall.Errno
	switch r.ErrorCode {
	case "ResourceNotFound", "ParentNotFound":
		cause = syscall.ENOENT
	case "ResourceAlreadyExists", "RenameCannotOverwriteDestinationFile":
		cause = syscall.EEXIST
	case "DirectoryNotEmpty":
		cause = syscall.ENOTEMPTY
	case "FileLockConflict", "RequestByFileIdStateConflict":
		cause = syscall.EAGAIN
	case "SharingViolation", "DeletePending", "LeaseAlreadyPresent", "LeaseIdMissing", "LeaseIdMissingWithFileOperation":
		cause = syscall.EBUSY
	case "LeaseIdMismatchWithFileOperation", "LeaseIdMismatchWithLeaseOperation", "LeaseIdMismatch", "LeaseLost", "LeaseNotPresentWithFileOperation":
		cause = syscall.ESTALE
	case "InvalidResourceName", "InvalidFileOrDirectoryPathName", "InvalidUri":
		cause = syscall.EINVAL
	case "ReadOnlyAttribute":
		cause = syscall.EACCES
	case "ShareSizeLimitReached":
		cause = syscall.ENOSPC
	default:
		if r.StatusCode == http.StatusForbidden || r.StatusCode == http.StatusUnauthorized {
			cause = syscall.EACCES
		} else {
			cause = syscall.EIO
		}
	}
	return fmt.Errorf("FileREST %s (HTTP %d): %w", r.ErrorCode, r.StatusCode, cause)
}

func validName(name string) bool {
	if name == "" || path.IsAbs(name) || path.Clean(name) != name || name == "." || name == ".." ||
		strings.HasPrefix(name, "../") || strings.ContainsAny(name, "\\?*:\"<>|\x00") {
		return false
	}
	// SDK rename trims leading/trailing whitespace from the destination.
	return strings.TrimSpace(name) == name
}

func (b *backend) dir(name string) *directory.Client {
	d := b.root
	for part := range strings.SplitSeq(name, "/") {
		if part != "" && part != "." {
			d = d.NewSubdirectoryClient(part)
		}
	}
	return d
}

func (b *backend) file(name string) *file.Client {
	return b.dir(path.Dir(name)).NewFileClient(path.Base(name))
}

func (b *backend) MappedPermissions() bool { return b.ids != nil }
func (b *backend) MFSymlinks() bool        { return b.mfsymlinks }
func (b *backend) StatFs() (*syscall.Statfs_t, bool, error) {
	p, err := b.share.GetStatistics(context.Background(), nil)
	if err != nil {
		return nil, false, serviceError(err)
	}
	if p.ShareUsageBytes == nil || *p.ShareUsageBytes < 0 {
		return nil, false, errors.New("FileREST missing share usage")
	}
	free := (b.quota - min(b.quota, uint64(*p.ShareUsageBytes))) / 4096
	return &syscall.Statfs_t{Bsize: 4096, Frsize: 4096, Blocks: b.quota / 4096, Bfree: free, Bavail: free}, true, nil
}
