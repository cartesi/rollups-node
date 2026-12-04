// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package snapshot

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"golang.org/x/sys/unix"
)

const boundaries = "boundaries"
const areaMode = 0o750

// Area confines Advancer writes to one database and application registration.
type Area struct {
	root *os.Root
	uri  string
}

// OpenArea opens the application area within the operator's configured mount.
// Only the Advancer may create directories in this area.
func OpenArea(directory, databaseID string, app *model.Application, create bool) (*Area, error) {
	if app.ID < 1 || !databaseIDPattern.MatchString(databaseID) {
		return nil, fmt.Errorf("invalid identity for snapshot area")
	}
	application := strconv.FormatInt(app.ID, 10) + "-" + app.IApplicationAddress.Hex()
	absolute, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	if create {
		if err := ensureMount(absolute); err != nil {
			return nil, err
		}
	}
	root, err := os.OpenRoot(absolute)
	if err != nil {
		return nil, err
	}
	for _, component := range []string{boundaries, databaseID, application} {
		next, openErr := openDirectory(root, component, create)
		closeErr := root.Close()
		if err := errors.Join(openErr, closeErr); err != nil {
			if next != nil {
				err = errors.Join(err, next.Close())
			}
			return nil, fmt.Errorf("open snapshot directory %q: %w", component, err)
		}
		root = next
	}
	return &Area{root: root, uri: path.Join(boundaries, databaseID, application)}, nil
}

// LockWriter reserves the snapshot volume until the returned file is closed.
// Keep the reservation through the last database commit and worker shutdown.
func LockWriter(directory string) (*os.File, error) {
	absolute, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	if err := ensureMount(absolute); err != nil {
		return nil, err
	}
	volume, err := os.Open(absolute) //nolint:gosec // Operator-configured directory.
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(volume.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, errors.Join(fmt.Errorf("lock snapshot volume %q for Advancer: %w", absolute, err), volume.Close())
	}
	return volume, nil
}

// ensureMount makes each newly created ancestor durable before using it.
func ensureMount(directory string) error {
	parent := filepath.Dir(directory)
	if parent == directory {
		return nil
	}
	_, err := os.Stat(directory) //nolint:gosec // Use the operator-configured base, outside the managed area.
	create := errors.Is(err, fs.ErrNotExist)
	if err != nil && !create {
		return err
	}
	if create {
		if err := ensureMount(parent); err != nil {
			return err
		}
	}
	parentRoot, err := os.OpenRoot(parent)
	if errors.Is(err, fs.ErrPermission) && !create {
		// An operator can provision the root under a traversal-only ancestor.
		// In that layout the Advancer cannot have created the root itself.
		return nil
	}
	if err != nil {
		return err
	}
	defer parentRoot.Close()
	if create {
		if err := parentRoot.Mkdir(filepath.Base(directory), areaMode); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return syncDirectory(parentRoot)
}

var databaseIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func openDirectory(parent *os.Root, name string, create bool) (*os.Root, error) {
	if create {
		if err := parent.Mkdir(name, areaMode); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("snapshot area entry %q is not a directory", name)
	}
	if create {
		if err := syncDirectory(parent); err != nil {
			return nil, err
		}
	}
	return parent.OpenRoot(name)
}

func syncDirectory(root *os.Root) error {
	directory, err := root.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}

func (a *Area) Close() error { return a.root.Close() }

func (a *Area) URI(position uint64) string {
	return path.Join(a.uri, strconv.FormatUint(position, 10))
}

// Image checks that an archive's metadata and files are inside the expected
// directory, then returns the absolute path used by the local emulator.
func (a *Area) Image(position uint64, uri string) (string, error) {
	if position == 0 || uri != a.URI(position) {
		return "", fmt.Errorf("snapshot URI %q does not identify position %d in this area", uri, position)
	}
	name := strconv.FormatUint(position, 10)
	if _, err := a.root.Lstat(name); errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%w: %w", ErrMissingDirectory, err)
	} else if err != nil {
		return "", err
	}
	return a.image(name)
}

func (a *Area) image(name string) (string, error) {
	image, err := openDirectory(a.root, name, false)
	if err != nil {
		return "", err
	}
	defer image.Close()
	directory, err := image.Open(".")
	if err != nil {
		return "", err
	}
	entries, readErr := directory.ReadDir(-1)
	if err := errors.Join(readErr, directory.Close()); err != nil {
		return "", err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			return "", fmt.Errorf("snapshot entry %q is not a regular file", entry.Name())
		}
	}
	if err := checkArchiveConfig(image); err != nil {
		return "", err
	}
	return image.Name(), nil
}

func checkArchiveConfig(image *os.Root) error {
	config, err := image.Open("config.json")
	if err != nil {
		return fmt.Errorf("open snapshot config.json: %w", err)
	}
	defer config.Close()
	var archive struct {
		Version uint64 `json:"archive_version"`
		Config  struct {
			VirtIO    []json.RawMessage `json:"virtio"`
			Processor struct {
				Registers struct {
					Unreproducible uint64 `json:"iunrep"`
				} `json:"registers"`
			} `json:"processor"`
		} `json:"config"`
	}
	if err := json.NewDecoder(config).Decode(&archive); err != nil {
		return fmt.Errorf("read snapshot config.json: %w", err)
	}
	const archiveVersion = 9 // Cartesi Machine SDK 0.23.
	if archive.Version != archiveVersion {
		return fmt.Errorf("snapshot archive version %d requires a compatible SDK; Cartesi Machine 0.23 reads version %d",
			archive.Version, archiveVersion)
	}
	if len(archive.Config.VirtIO) != 0 || archive.Config.Processor.Registers.Unreproducible != 0 {
		return fmt.Errorf("snapshot archive enables unreproducible host interaction")
	}
	return nil
}

// Publish writes a machine archive, verifies it, and publishes its directory
// under a unique position. A successful return authorizes the database write.
func (a *Area) Publish(
	ctx context.Context,
	position uint64,
	store func(context.Context, string) error,
	verify func(context.Context, string) error,
) (string, error) {
	if position == 0 {
		return "", fmt.Errorf("position zero uses the application template")
	}
	name := strconv.FormatUint(position, 10)
	temp := "temp-" + rand.Text()
	tempPath := filepath.Join(a.root.Name(), temp)
	defer a.root.RemoveAll(temp) //nolint:errcheck // Startup will reconcile a remaining temporary archive.
	if err := store(ctx, tempPath); err != nil {
		return "", fmt.Errorf("store snapshot %q: %w", tempPath, err)
	}
	image, err := a.image(temp)
	if err != nil {
		return "", fmt.Errorf("open stored snapshot %q: %w", tempPath, err)
	}
	if err := verify(ctx, image); err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("verify stored snapshot %q: %w", image, err)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := emulator.SyncStored(image); err != nil {
		return "", fmt.Errorf("sync stored snapshot %q: %w", image, err)
	}
	if err := a.rename(temp, name); err != nil {
		return "", fmt.Errorf("publish snapshot %q: %w", filepath.Join(a.root.Name(), name), err)
	}
	return a.URI(position), nil
}

// Reconcile sets aside files that do not have a durable registry reference.
// The caller holds the application lock through this operation. The returned
// private names can be removed after it releases the lock.
func (a *Area) Reconcile(ctx context.Context, references map[uint64]string, reportUnknown func(string)) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for position, uri := range references {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if position == 0 || uri != a.URI(position) {
			return nil, fmt.Errorf("snapshot catalog has an unexpected URI %q for position %d", uri, position)
		}
	}
	directory, err := a.root.Open(".")
	if err != nil {
		return nil, err
	}
	entries, readErr := directory.ReadDir(-1)
	if err := errors.Join(readErr, directory.Close()); err != nil {
		return nil, err
	}
	var trash []string
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return trash, err
		}
		name := entry.Name()
		if !entry.IsDir() {
			reportUnknown(name)
			continue
		}
		if privateName(name, "trash-") {
			trash = append(trash, name)
			continue
		}
		position, err := strconv.ParseUint(name, 10, 64)
		if position > 0 && err == nil && strconv.FormatUint(position, 10) == name {
			if _, found := references[position]; found {
				continue
			}
		} else if !privateName(name, "temp-") {
			reportUnknown(name)
			continue
		}
		dest, err := a.setAside(name)
		if err != nil {
			return trash, err
		}
		trash = append(trash, dest)
	}
	if err := ctx.Err(); err != nil {
		return trash, err
	}
	if len(trash) != 0 {
		// A previous rename may have succeeded before its directory sync failed.
		if err := syncDirectory(a.root); err != nil {
			return nil, err
		}
	}
	return trash, nil
}

func privateName(name, prefix string) bool {
	const tokenLength = 26
	if !strings.HasPrefix(name, prefix) || len(name) != len(prefix)+tokenLength {
		return false
	}
	for _, char := range name[len(prefix):] {
		if !strings.ContainsRune("ABCDEFGHIJKLMNOPQRSTUVWXYZ234567", char) {
			return false
		}
	}
	return true
}

func (a *Area) setAside(name string) (string, error) {
	trash := "trash-" + rand.Text()
	if err := a.rename(name, trash); err != nil {
		return "", fmt.Errorf("set aside snapshot %q: %w", name, err)
	}
	return trash, nil
}

// Retire moves a released image out of the public namespace. The caller can
// delete the returned private directory after the rename is durable.
func (a *Area) Retire(position uint64) (string, error) {
	name := strconv.FormatUint(position, 10)
	info, err := a.root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if position == 0 || !info.IsDir() {
		return "", fmt.Errorf("invalid directory for snapshot position %d", position)
	}
	return a.setAside(name)
}

func (a *Area) RemoveTrash(name string) error {
	if !privateName(name, "trash-") {
		return fmt.Errorf("invalid snapshot removal name %q", name)
	}
	if err := a.root.RemoveAll(name); err != nil {
		return err
	}
	return syncDirectory(a.root)
}

func (a *Area) rename(from, to string) error {
	directory, err := a.root.Open(".")
	if err != nil {
		return err
	}
	defer directory.Close()
	if err := renameExclusive(int(directory.Fd()), from, to); err != nil {
		if errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EINVAL) {
			return fmt.Errorf("filesystem does not support the requested exclusive directory rename: %w", err)
		}
		return err
	}
	return directory.Sync()
}
