// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package snapshot

import "golang.org/x/sys/unix"

func renameExclusive(directory int, from, to string) error {
	return unix.Renameat2(directory, from, directory, to, unix.RENAME_NOREPLACE)
}
