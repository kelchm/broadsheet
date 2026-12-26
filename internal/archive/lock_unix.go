//go:build unix

package archive

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

const lockFile = ".archive.lock"

// lockArchive acquires an exclusive cross-process flock on <Root>/.archive.lock
// so concurrent writers (e.g. broadsheet-server and the broadsheet CLI) cannot
// interleave read-preserve-replace or prune sequences and lose revisions.
func (s *Store) lockArchive() (func(), error) {
	if err := os.MkdirAll(s.Root, 0o750); err != nil {
		return nil, fmt.Errorf("archive: mkdir root %s: %w", s.Root, err)
	}
	f, err := os.OpenFile(filepath.Join(s.Root, lockFile), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: internal archive lock path under s.Root
	if err != nil {
		return nil, fmt.Errorf("archive: open lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("archive: flock: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
