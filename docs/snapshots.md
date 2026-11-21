# Machine snapshots

The Advancer stores full Cartesi Machine images at input boundaries. Authority,
Quorum, and PRT use the same storage. A position identifies the next input. An
image at position 108 includes the result of input 107. A rejection counts as
one completed input. A terminal input does not produce a usable next position.

The Advancer stores the final position of each completed epoch. If a periodic
image has the same position, the Advancer uses that image. An empty epoch uses
the preceding position. The template provides position zero.

## Set the interval

Set `snapshot_gap_inputs` for each application with the CLI.
See [Application execution parameters](execution-parameters.md) for the
other execution parameters and the procedure for long inputs.

```sh
cartesi-rollups-cli app execution-parameters set my-app snapshot_gap_inputs 64
```

| Value | Behavior |
| --- | --- |
| 0 | Store only epoch boundaries. This is the default for Authority and Quorum. |
| 1 | Store after every completed input that leaves the machine ready for the next input. |
| 2 or more | Store every N completed inputs from the start of the epoch, and at the end of the epoch. The PRT default is 64. |

PRT requires an interval of at least 1. The first completed input of an epoch
commits the interval for that epoch. A configuration change after the Advancer
starts that input applies to the next epoch if the first result commits. A
failed attempt can read the new interval when it runs again. Execution
parameter JSON represents the interval as a hexadecimal unsigned integer.

In the execution-parameters file for `deploy application` or `app register`,
use `"snapshot_gap_inputs": "0x40"` for an interval of 64. If the file omits
this key, the CLI applies the default for the consensus. Replace the legacy
`snapshot_policy` key when you reuse a file. The deploy command checks these
parameters before it sends the transaction.

Use `--snapshot-gap-inputs` on either command to set the interval at
registration. An explicit flag overrides the file. Omit both settings to use
the consensus default. The CLI validates the selected value, including an
explicit zero, before registration or deployment.

For PRT, measure the time to load a boundary, replay up to N minus one inputs,
and execute the disputed input. Choose a value that leaves time for the other
dispute operations. A smaller interval reduces replay and uses more disk space.

## Storage and retention

`CARTESI_SNAPSHOTS_DIR` is the root of the snapshot volume. The Advancer stores
images in `boundaries/<database-id>/<app-id>-<app-address>/<position>` under
this root. The database stores the relative URI.

Use a volume that supports exclusive directory rename and durable file and
directory synchronization. An exclusive directory rename is atomic and cannot
replace an existing destination. Do not use NFS, Amazon EFS, Azure Files over
NFS, 9p, or CephFS through the Linux kernel client for `CARTESI_SNAPSHOTS_DIR`.
For FUSE, support for exclusive directory rename depends on the server.

In a new snapshot area, the first snapshot publication can expose this failure
long after startup. The Advancer logs `Required snapshot could not be published`
with the error `filesystem does not support the requested exclusive directory rename`
and sets the application to `FAILED`. Move the snapshot area to a supported volume
before you clear `FAILED`. In an existing area, the same cause can also appear
under `Snapshot startup reconciliation deferred`, `Snapshot reconciliation deferred`
or `Snapshot retention deferred`.

Only the Advancer can write the snapshot area.
Keep the root and its ancestors under trusted administration. Give reader
processes a read-only mount. Keep submounts and bind mounts out of
`boundaries`. Use a separate snapshot area for each copy of a restored
database that can run independently.

The Advancer keeps the final position of the highest accepted epoch known to
the node. It also keeps every saved position after that point. This preserves
an image for emergency withdrawal and the inputs that can still be disputed.
The Advancer verifies the replacement before it releases older references. It
then removes their directories. It leaves the images in place when it cannot
verify the replacement. After the release commits, the Advancer renames old
images to private `trash-*` directories. It retries failed private directory
deletions on the next reconciliation or restart. These files occupy disk
space while the application continues to advance.

Mount the same snapshot volume at each service's `CARTESI_SNAPSHOTS_DIR`
before starting the node. If the Advancer and PRT run on different hosts,
keep the writable volume on the Advancer host, for example on ext4 or XFS.
Export that volume as a read-only SMB share to the PRT host and mount the
share at its `CARTESI_SNAPSHOTS_DIR`. The Advancer publishes and synchronizes
images on the local filesystem. Give the PRT service access to the same files
as soon as the Advancer publishes them, without a second writer or an
asynchronous copy. Test a snapshot publication and a PRT replay from the
share before you use this layout in production.

If the mount is absent or the path changes, the
Advancer can create an empty area and replay from the template. New snapshots
then use the current filesystem. Stop the Advancer and restore the correct
mount or configuration if you see missing images across many positions.
Full replay can exceed the remaining time for a PRT dispute.

`app remove` leaves the application's snapshot directory on disk. After
removal, confirm the database ID, application ID, and address. Confirm that
no active reader or backup needs the directory and preserve any image
needed for withdrawal or defense. Then remove only that application's
directory from the snapshot volume.

Use `finalized` as the block policy in production. With `safe` or `latest`,
a reorganization can remove an acceptance that already caused the node to
discard earlier images. To recover, reconstruct the database and machine from
canonical inputs. Replay can take longer than the remaining time for a dispute.

All images are full. Estimate disk use as the measured allocated size of one
image times the number of saved positions from the last accepted epoch through
the current input. Add space for the image being published and for a delay in
acceptance. For example, 10,000 unaccepted inputs with an interval of 64
produce about 157 periodic and final images. At 543 MB per image, these images
use about 85 GB per application. Use an external free-space monitor and a
snapshot volume separate from PostgreSQL. The Advancer does not select a
different storage method when reflinks are available.

## Diagnose a load or publication failure

| Log message | Meaning and action |
| --- | --- |
| `Registered snapshot directory is missing` | The Advancer starts from an earlier verified image or the template and verifies replay against the stored input results. The log identifies the application, position, expected machine root, and URI. |
| `Snapshot machine root differs from its registered root` | The bytes reconstruct to a different machine root. For `purpose=advance`, the node records `CORRUPTED` and stops dependent work. Restore a verified image or reconstruct the application from canonical inputs. For a PRT dispute preparation, the node records no status and tries the same image again at each attempt. Move this image out of the snapshot area of the Advancer volume and keep it for diagnosis, then restore a verified image. Without the image, the next preparation loads an earlier snapshot or the template. |
| `Could not open registered snapshot` | The node could not open or verify an image that exists. The cause can be the host (the mount, the permissions, a slow share, `load_deadline`, an emulator mismatch) or the image. For `purpose=advance`, the Advancer defers the load and tries again. A PRT dispute preparation tries the same image again at each attempt. First check the mount, the permissions and `load_deadline` on this host: a host cause fails every image, and the removal of images does not help. If other images of the same mount load and this image still fails, move it out of the snapshot area of the Advancer volume and keep it. The next preparation then loads an earlier snapshot or the template. An epoch image can be the image for withdrawals; do not delete it. |
| `Registered epoch snapshot directory is missing` | The Advancer publishes the image again from the current machine when its proof matches the registered machine Merkle root. Check the volume and path if this repeats. |
| `Registered epoch snapshot verification deferred` | A registered image could not be read or verified. The Advancer keeps it, leaves the proof pending, and retries. Check the URI, expected machine Merkle root, permissions, I/O errors, and SDK compatibility. |
| `Epoch snapshot boundary failed integrity verification` | The epoch proof machine Merkle root differs from the root on the last canonical input or the template, or verification computed a different root from the registered image. The node records `CORRUPTED`. Preserve the image and catalog for diagnosis. |
| `Could not remove private snapshot directory` | The database already released the image. Check permissions and available space in the reported application directory. The Advancer can continue. |
| `Required snapshot could not be published` | The Advancer closes the runtime and records `FAILED` with the cause. A periodic input result that did not commit remains pending. A final proof that did not commit remains pending. Correct the storage or runtime fault before you clear `FAILED`. |
| `Snapshot startup reconciliation deferred` or `Snapshot reconciliation deferred` | The Advancer could not confirm the catalog or reconcile the public snapshot directories. It retries before it starts or advances the affected machine. |
| `Accepted epoch has no matching registered snapshot` or `Accepted epoch snapshot could not be verified` | The Advancer keeps the older images. Use the reported epoch, position, and machine root to recover the withdrawal image. |

`CORRUPTED` is a terminal status. Restoring a file alone does not clear it.
Restore a consistent database and snapshot backup with a healthy application,
or rebuild the database and replay canonical inputs into a new snapshot area.

After a restart, the Advancer waits for any earlier database transaction that
can still register an image. It removes orphaned directories in the app area
before it loads that application. Keep the database identity and archive
directory together in backups.

If reconciliation reports a persistent error when it moves a public snapshot
directory, identify the application and position from the log. Stop the
Advancer. Confirm the mount from the node configuration and confirm the
database and application IDs in the current catalog. The directory at position `p` is unreferenced only if the
row in `input` with this `epoch_application_id` and index `p - 1` has no
snapshot URI. Confirm that readers and backups no longer need the directory.
Correct its permissions or filesystem flags, or move that specific directory
to quarantine outside the managed area. Then start the Advancer. Investigate
the volume if the error is a synchronization failure or an I/O error.

The pre-release schema change requires a new database and replay of canonical
inputs. Preserve the legacy images needed by active withdrawals or defenses,
and keep the SDK that wrote them. The new catalog uses a separate directory
and does not register those images. This release uses emulator 0.23 and archive
version 9. Rebuild version 8 archives with a compatible template and the
canonical inputs.
