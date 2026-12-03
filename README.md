# Blobfuse - A Microsoft supported Azure Storage FUSE driver
## About

Blobfuse is an open source project developed to provide a virtual filesystem backed by the Azure Storage. It uses the libfuse open source library (fuse3) to communicate with the Linux FUSE kernel module, and implements the filesystem operations using the Azure Storage REST APIs. BlobFuse lets Linux workloads use Azure Blob Storage like a local file system for several scenarios, including AI/ML training and checkpointing, HPC simulations, Kubernetes stateful workloads, big data analytics/preprocessing, and large-scale backup and archiving. BlobFuse supports standard file operations with caching, offers health monitoring and blob filtering, and can preload containers or folders into the local cache for faster access.

BlobFuse supports two operating modes: a **caching** mode that works by caching data locally on VM nodes, ideal for repeatedly accessed data that fits on VM local storage, and a **streaming** mode that reads large files in chunks directly from storage for big AI/ML, genomics, or HPC workloads. This [article](https://learn.microsoft.com/azure/storage/blobs/blobfuse2-streaming-versus-caching) helps you decide which mode is best suited for your workloads.
> [!NOTE]
> BlobFuse v2 is the latest version of BlobFuse and has many significant improvements over BlobFuse v1. BlobFuse v1 support ends in September 2026. Migrate to BlobFuse v2 by using the provided [instructions](https://github.com/Azure/azure-storage-fuse/blob/main/MIGRATION.md).

Detailed documentation of BlobFuse is [here](https://learn.microsoft.com/azure/storage/blobs/blobfuse2-what-is).  
Please submit any issues/feature requests/questions [here](https://github.com/azure/azure-storage-fuse/issues).

## Install BlobFuse
You can install BlobFuse from Microsoft repositories for Linux by using simple commands to install the BlobFuse package. If no package is available for your distribution and version, you can build the binary from source code. Refer to the [instructions](https://learn.microsoft.com/azure/storage/blobs/blobfuse2-mount-container) for details.

## Mount BlobFuse
You can mount a container by using the `mount` command. You can either include your desired configuration settings as command line parameters or provide a configuration file that contains your settings. Refer the [page](https://learn.microsoft.com/azure/storage/blobs/blobfuse2-install) for details.

### Mount an Azure Files share (experimental)

The optional `azfiles` backend mounts an **SMB-enabled Azure Files share over HTTPS**. It does not negotiate SMB or require port 445. Generate a config with `blobfuse2 gen-config --azfiles --o files.yaml`, set `azfiles.account-name` and `azfiles.share`, and supply `AZURE_STORAGE_KEY` through your environment or secret manager. Only Shared Key authentication and the Azure public cloud endpoint are supported. Do not put an account key in the command line or check it into source control.

```sh
mkdir -p "$HOME/azurefiles"
blobfuse2 mount "$HOME/azurefiles" --config-file=files.yaml
# When finished:
blobfuse2 unmount "$HOME/azurefiles"
```

Use the pipeline `components: [libfuse, azfiles]`. File and directory creation, listing, rename, delete, truncate, and range I/O go directly to the share. Blob caches, FUSE writeback and kernel data/metadata caching are disabled for this backend.

**Sparse files.** Use `fallocate --punch-hole --keep-size` to zero a byte range without changing the file size. FileREST frees complete 512-byte sectors; partially covered sectors can remain allocated. An operation past EOF does not extend the file. FUSE3 builds with recent libfuse headers (3.10 or later recommended) support `SEEK_DATA`/`SEEK_HOLE` for sparse-aware copies; FUSE2 has no seek callback. Other allocation modes, including guaranteed preallocation, are not implemented.

**File identity.** `stat` and `readdir` expose the Azure file ID as the inode number. When FUSE supplies a regular-file handle, `fstat` uses [Get File Properties by File ID](https://learn.microsoft.com/en-us/rest/api/storageservices/get-file-properties-by-file-id) rather than looking up its old name (SMB, service version 2026-04-06 or later). Linux can also send `fstat` as a path-only request. FileFuse tracks renames made through the same mount; if another client reuses a name while its old file is still open, ambiguous path-only attribute requests return `ESTALE` until the old handle closes. This does not make content I/O or unlink-while-open POSIX-compatible.

**Create and truncate.** When two clients race to create a regular file, `O_CREAT` without `O_EXCL` opens the winner subject to its permissions and writer leases; `O_EXCL` returns `EEXIST` to the loser. A path-based truncate can reuse this mount's writer lease after checking the file ID. It cannot borrow a different mount's lease. To repeat these checks on a test share, run [the POSIX mount test](test/scripts/test_azfiles_posix.py) with `python3 test/scripts/test_azfiles_posix.py /mnt/exclusive-a /mnt/exclusive-b`.

| `azfiles.write-mode` | Concurrent writes |
|---|---|
| `exclusive` (default) | Each writable open holds a whole-file Azure Files lease until the last close. A competing writer gets `EBUSY`; readers can still read. Append and truncate use the writer's lease. |
| `shared-range` | Multiple clients can update disjoint ranges of an existing, pre-sized file. Overlapping unlocked writes are not ordered. `O_APPEND` is rejected; growth and truncate need a temporary exclusive lease. Coordinate file size and namespace changes outside the mount. |
| `lease-per-write` | Multiple writers can keep a file open. Each nonempty write takes a whole-file lease, checks the file ID captured at open, and uses that lease for any resize and all range uploads before releasing it. If the name now identifies another file, the write returns `ESTALE` without changing the replacement. Even disjoint writes contend: if the lease is busy the write returns `EBUSY`, not a queued write. `O_APPEND` is rejected. |

Set `azfiles.write-mode: lease-per-write` in the mount config or pass `--azfiles-write-mode=lease-per-write` when mounting. The lease covers one FUSE write request, not an entire application transaction; it is released explicitly, not by a short expiration timer.

This is **not a drop-in replacement for CIFS**. FileREST honors conflicting SMB byte-range locks but cannot take them: `fcntl` locks and `flock` are not distributed locks on this mount. Use native SMB when applications require those locks, durable opens across rename/unlink or general Windows ACL support. FileREST addresses files by path; do not rename, unlink or replace open files or their parents. Extending a file and writing its data are separate requests; a failed write can leave a zero-filled extension or a committed prefix. Write completion acknowledges the REST request, not a transaction across writes.

Leases do not expire. After a crash or network failure, confirm the writer is stopped before an administrator **breaks the lease on that specific file** using Azure Files. BlobFuse never breaks another writer's lease. An interrupted create can also leave a `.filefuse-*` staging directory; inspect it before removing it.

To repeat the [multi-writer check](test/scripts/test_azfiles_writers.py), mount the same test share at three distinct paths (one `exclusive`, two `shared-range`) and run `python3 test/scripts/test_azfiles_writers.py /mnt/exclusive /mnt/shared-a /mnt/shared-b`. Add `--lease-per-write /mnt/guarded` with a fourth mount to verify that a stale descriptor can neither overwrite nor extend a replacement file. The test creates a unique directory and removes it afterward.

To see which Linux operations your configuration supports, run the [Linux syscall probe](test/scripts/test_azfiles_linux.py): `python3 test/scripts/test_azfiles_linux.py /mnt/guard-a --peer /mnt/guard-b`. Use two independent writable mounts of the same test share; for a local control, run against a writable tmpfs directory without `--peer`. The probe uses a fresh directory, checks what the peer observes, and exits 0 if all probes pass, 1 for observed gaps or different semantics, and 2 for probe errors. A safe `ESTALE` after name reuse passes the replacement-protection check; it is not POSIX descriptor continuity.

**Timestamps.** Use `touch -m` on an existing file or directory to set its modification time over FileREST. The service stores 100-nanosecond increments. For `utimensat()`/`futimens()`, specify `UTIME_OMIT` for access time: the SMB FileREST API cannot set `atime`. A combined request fails with `EOPNOTSUPP` without changing `mtime`; reported `atime` is still derived from `mtime`. Do not reuse the path of a still-open file: Linux may send even an fd-based operation without a file handle.

**Symbolic links.** Set `azfiles.mfsymlinks: true` (or mount with `--azfiles-mfsymlinks`) to create and follow links shared with Linux CIFS mounts using `-o mfsymlinks`. These are not native SMB links: clients without the option see a **1,067-byte regular file**. Targets can be relative, absolute or dangling, up to 1,024 **bytes**. Relative paths resolve from the link's directory; absolute paths resolve from the accessing process's root, not the share root. Enable this only on shares whose writers you trust: a writer can create a valid marker pointing outside the mount. Looking up or listing a 1,067-byte file costs an extra FileREST read to verify its contents. Hard links are not supported.

On native CIFS, use `lstat` rather than the type hint from `readdir` to identify a link. With the SID maps below, FileFuse creates the backing file as `0644` for the caller's mapped owner and group, while `lstat` reports the link itself as `0777`. Without maps, the share's inherited ACL controls who can rewrite a marker.

**Optional Unix permissions on SMB.** Without SID maps, the mount continues to report mount-wide permissions: a create mode of `0600` alone is not a privacy boundary. On a dedicated, administratively managed share you can supply both maps under `azfiles` (replace the example SIDs with real domain identities):

```yaml
  uid-map: {"1000": "S-1-5-21-111-222-333-1001"}
  gid-map: {"1000": "S-1-5-21-111-222-333-2001"}
```

In this mode, create and mkdir set a protected Windows DACL in the creation request. `stat`, `chmod` and `chown` use the stored descriptor, not user metadata. Linux checks access with `default_permissions`. Configure consistent ID maps **and group memberships** on every participating host. The projection supports protected allow-only ACLs for owner, mapped group and Everyone, where owner rights include group rights and group rights include Everyone's rights (for example `0600`, `0640`, `0755`). Directory write requires search permission. Special mode bits, inherited ACEs, extra trustees, unmapped owners/groups and richer ACLs are not approximated. Directory ACL changes must be coordinated with other clients: SMB FileREST has no directory lease or conditional ACL update.

Only enable this option after an administrator provisions a compatible **share root**. For example, an SDDL descriptor for a dedicated `0770` root is `O:<user-SID>G:<group-SID>D:P(A;;0x1201ff;;;<user-SID>)(A;;0x1201ff;;;<group-SID>)`. Do not replace an existing business share's ACL to make it mountable. The mount refuses an unrepresentable root; access to unrepresentable children fails closed. Native SMB clients must use their own identities for these ACLs to restrict access. An account-key client is privileged, including a different mount that does not enable these checks.

## Run BlobFuse in a container
Container images with BlobFuse are published for x86_64 and arm64 to the GitHub Container Registry and Azure Container Registry. Refer to the [instructions](docker/README.md) to pull, run, or build an image.

## BlobFuse Logging
By default, BlobFuse logs warnings to the system log. However, you can route logs to a local directory, change which types of information appear in logs, or disable logs entirely by changing the default configuration. Refer the [page](https://learn.microsoft.com/azure/storage/blobs/blobfuse2-enable-logs) for details.

## Monitor BlobFuse
Health monitor is a tool that you use to monitor mount activities and resource usage. This [article](https://learn.microsoft.com/azure/storage/blobs/blobfuse2-health-monitor) describes what data you can obtain, and how to enable health monitor and view output reports.

## Find help from your command prompt
To see a list of commands, type `blobfuse2 -h` and then press the ENTER key.
To learn about a specific command, just include the name of the command (For example: `blobfuse2 mount -h`).

## Limitations and known issues with BlobFuse
Refer the [page](https://learn.microsoft.com/en-us/azure/storage/blobs/blobfuse2-known-issues) for limitations and known issues.  
For troubleshooting common issues, refer this [page](https://learn.microsoft.com/azure/storage/blobs/blobfuse2-troubleshooting).

## License
This project is licensed under MIT.
 
## Contributing
This project welcomes contributions and suggestions.  Most contributions 
require you to agree to a Contributor License Agreement (CLA) declaring 
that you have the right to, and actually do, grant us the rights to use 
your contribution. For details, visit https://cla.microsoft.com.

When you submit a pull request, a CLA-bot will automatically determine 
whether you need to provide a CLA and decorate the PR appropriately 
(e.g., label, comment). Simply follow the instructions provided by the 
bot. You will only need to do this once across all repos using our CLA.

This project has adopted the [Microsoft Open Source Code of Conduct](https://opensource.microsoft.com/codeofconduct/).
For more information see the [Code of Conduct FAQ](https://opensource.microsoft.com/codeofconduct/faq/) or
contact [opencode@microsoft.com](mailto:opencode@microsoft.com) with any additional questions or comments.


