// Package scratch provides a linear bump arena and lazy ArenaProvider for frame-scoped hot paths.
// It manages alignment, buffer placement, and scoped checkpoint unwinding.
// The arena does not grow, and a full arena returns ErrArenaFull.
// Use caller-stack arrays first for small bounded temporaries (up to 1 KiB)
// and pointer-carrying small sets.
//
// WARNING: Arena memory must not hold Go pointers. See CP-49.
package scratch
