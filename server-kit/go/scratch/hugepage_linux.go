//go:build linux

package scratch

import (
	"os"

	"golang.org/x/sys/unix"
)

// HugePageSize is the standard 2 MiB huge page size on x86_64 and ARM64.
const HugePageSize = 2 * 1024 * 1024

// AdviseHugePage requests 2 MiB transparent huge pages for page-aligned interior spans.
// It ignores buffers whose aligned interior is smaller than HugePageSize.
func AdviseHugePage(raw []byte) error {
	aligned := pageAlignedSubslice(raw, os.Getpagesize())
	if len(aligned) < HugePageSize {
		return nil
	}
	return unix.Madvise(aligned, unix.MADV_HUGEPAGE)
}
