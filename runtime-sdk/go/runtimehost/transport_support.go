package runtimehost

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

var (
	ErrProcessTransportUnsupported      = errors.New("process transport is not supported on this runtime")
	ErrSharedMemoryTransportUnsupported = errors.New("shared memory transport is not supported on this runtime")
	ErrFFITransportUnsupported          = errors.New("ffi runtime transport is not supported on this runtime")
)

const DefaultProcessExchangeTimeout = 30 * time.Second

type ProcessTransportSupport struct {
	Requested ProcessTransportMode   `json:"requested"`
	Resolved  ProcessTransportMode   `json:"resolved"`
	Supported []ProcessTransportMode `json:"supported"`
	Fallback  bool                   `json:"fallback"`
	Reason    string                 `json:"reason,omitempty"`
}

type ProcessWorkerSnapshot struct {
	Index        int                  `json:"index"`
	Mode         ProcessTransportMode `json:"mode"`
	Busy         bool                 `json:"busy"`
	RestartCount uint32               `json:"restart_count"`
	LastError    string               `json:"last_error,omitempty"`
	LastStarted  time.Time            `json:"last_started,omitzero"`
	LastSuccess  time.Time            `json:"last_success,omitzero"`
	LastFailure  time.Time            `json:"last_failure,omitzero"`
}

type ProcessPoolDiagnostics struct {
	Transport         ProcessTransportSupport `json:"transport"`
	ExchangeTimeoutMS int64                   `json:"exchange_timeout_ms"`
	Workers           []ProcessWorkerSnapshot `json:"workers"`
}

func SupportedProcessTransports(sharedMemoryDir string) []ProcessTransportMode {
	supported := []ProcessTransportMode{ProcessTransportStdio}
	if ffiSupported() {
		supported = append(supported, ProcessTransportFFI)
	}
	if sharedMemorySupported(sharedMemoryDir) {
		supported = append(supported, ProcessTransportSharedMemory, ProcessTransportSharedMemoryEpoch)
	}
	return supported
}

func ResolveProcessTransportSupport(requested ProcessTransportMode, sharedMemoryDir string) (ProcessTransportSupport, error) {
	return ResolveSafeRustTransport(requested, sharedMemoryDir, false)
}

// ResolveSafeRustTransport promotes ProcessTransportFFI over shared memory when
// requested is ProcessTransportAuto and safeRustForbidUnsafe is true.
func ResolveSafeRustTransport(requested ProcessTransportMode, sharedMemoryDir string, safeRustForbidUnsafe bool) (ProcessTransportSupport, error) {
	mode := normalizeProcessTransportMode(requested)
	support := ProcessTransportSupport{
		Requested: mode,
		Supported: SupportedProcessTransports(sharedMemoryDir),
	}

	switch mode {
	case ProcessTransportAuto:
		if safeRustForbidUnsafe && ffiSupported() {
			support.Resolved = ProcessTransportFFI
			support.Reason = "safe Rust unit promoted to zero-copy in-process FFI"
			return support, nil
		}
		if sharedMemorySupported(sharedMemoryDir) {
			support.Resolved = ProcessTransportSharedMemory
			return support, nil
		}
		support.Resolved = ProcessTransportStdio
		support.Fallback = true
		support.Reason = "shared memory transport is unavailable on this runtime; using stdio"
		return support, nil
	case ProcessTransportFFI:
		if !ffiSupported() {
			return support, fmt.Errorf("%w: cgo-enabled linux or darwin build required", ErrFFITransportUnsupported)
		}
		support.Resolved = ProcessTransportFFI
		return support, nil
	case ProcessTransportStdio:
		support.Resolved = ProcessTransportStdio
		return support, nil
	case ProcessTransportSharedMemoryEpoch:
		// Never reached from Auto — see the mode's own comment. A pool asks for
		// this one by name or does not get it.
		if !sharedMemorySupported(sharedMemoryDir) {
			return support, fmt.Errorf("%w: linux or darwin runtime required", ErrSharedMemoryTransportUnsupported)
		}
		support.Resolved = ProcessTransportSharedMemoryEpoch
		return support, nil
	case ProcessTransportSharedMemory:
		if !sharedMemorySupported(sharedMemoryDir) {
			return support, fmt.Errorf("%w: linux runtime required", ErrSharedMemoryTransportUnsupported)
		}
		support.Resolved = ProcessTransportSharedMemory
		return support, nil
	default:
		return support, fmt.Errorf("%w %q", ErrProcessTransportUnsupported, strings.TrimSpace(string(requested)))
	}
}
