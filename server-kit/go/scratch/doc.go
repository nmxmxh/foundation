// Package scratch provides a linear bump arena for frame-scoped hot paths. It
// hides alignment, placement in the buffer, and huge page advice. The arena
// does not grow. A full arena returns ErrArenaFull.
//
// WARNING: Arena memory must not hold Go pointers. See CP-49.
package scratch
