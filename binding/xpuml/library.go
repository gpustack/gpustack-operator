// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package xpuml

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gpustack.ai/gpustack/binding"
)

const xpumlLibPathEnv = "XPUML_LIB_PATH"

var defaultLibPaths = []string{
	"/usr/local/xpu/so/libxpuml.so.1",
	"/usr/local/xpu/lib64/libxpuml.so.1",
	"libxpuml.so.1",
	"libxpuml.so",
	"/host/usr/local/xpu/so/libxpuml.so.1",
	"/host/usr/lib/libxpuml.so.1",
	"/host/usr/lib64/libxpuml.so.1",
}

// XPUML wraps the dynamically loaded Kunlunxin XPUML library (libxpuml.so.1).
type XPUML struct {
	so binding.Library
}

func resolveLibraryPaths(libPathEnv string) []string {
	var paths []string
	if override := strings.TrimSpace(libPathEnv); override != "" {
		if info, err := os.Stat(override); err == nil && info.IsDir() {
			paths = append(paths,
				filepath.Join(override, "libxpuml.so.1"),
				filepath.Join(override, "libxpuml.so"),
			)
		} else {
			paths = append(paths, override)
		}
	}
	return append(paths, defaultLibPaths...)
}

// New creates an XPUML instance configured to load libxpuml.so.1 with XPUML_LIB_PATH
// taking precedence over the standard Kunlunxin XRE and host fallback paths.
func New(opts ...binding.LibraryOption) *XPUML {
	so := binding.NewLibrary(resolveLibraryPaths(os.Getenv(xpumlLibPathEnv)), opts...)
	return NewWithLibrary(so)
}

// NewWithLibrary creates an XPUML instance backed by the provided binding.Library.
func NewWithLibrary(so binding.Library) *XPUML {
	return &XPUML{so: so}
}

// Path returns the resolved shared library path configured for this handle.
func (l *XPUML) Path() string {
	return l.so.Path()
}

// Init loads libxpuml.so.1 and initializes the XPUML runtime.
func (l *XPUML) Init() Return {
	if err := l.so.Load(); err != nil {
		return ERROR_LIBRARY_NOT_FOUND
	}
	if l.so.Lookup("xpumlInit") != nil {
		_ = l.so.Unload()
		return ERROR_FUNCTION_NOT_FOUND
	}
	ret := xpumlInit()
	if !ret.IsSuccess() {
		_ = l.so.Unload()
	}
	return ret
}

// Load loads libxpuml.so.1 without invoking xpumlInit. Callers that load directly (for example
// after ERROR_ALREADY_INITIALIZED in a shared process) must pair Load with Unload.
func (l *XPUML) Load() Return {
	if err := l.so.Load(); err != nil {
		return ERROR_LIBRARY_NOT_FOUND
	}
	return SUCCESS
}

// Unload decrements the shared-library reference count without calling xpumlShutdown.
// Use Unload in read-only probes that share a process with an active detector session.
func (l *XPUML) Unload() Return {
	if err := l.so.Unload(); err != nil {
		return ERROR_UNKNOWN
	}
	return SUCCESS
}

// Shutdown shuts down the XPUML runtime and unloads libxpuml.so.1.
func (l *XPUML) Shutdown() Return {
	if l.so.Lookup("xpumlShutdown") != nil {
		return ERROR_FUNCTION_NOT_FOUND
	}

	ret := xpumlShutdown()
	if !ret.IsSuccess() {
		return ret
	}
	if err := l.so.Unload(); err != nil {
		return ERROR_UNKNOWN
	}
	return ret
}

// ErrorString returns a human-readable description for r, consulting xpumlErrorString when exported
// and falling back to Return.Error otherwise.
func (l *XPUML) ErrorString(r Return) string {
	if l.so.Lookup("xpumlErrorString") == nil {
		if msg := xpumlErrorString(r); msg != "" {
			return msg
		}
	}
	return r.Error()
}

// SystemGetDriverVersion retrieves the Kunlunxin driver version string.
func (l *XPUML) SystemGetDriverVersion() (string, Return) {
	if l.so.Lookup("xpumlSystemGetDriverVersion") != nil {
		return "", ERROR_FUNCTION_NOT_FOUND
	}

	version := make([]byte, SYSTEM_DRIVER_VERSION_BUFFER_SIZE)
	ret := xpumlSystemGetDriverVersion(&version[0], SYSTEM_DRIVER_VERSION_BUFFER_SIZE)
	return string(version[:clen(version)]), ret
}

// IsSuccess reports whether the return code indicates success.
func (r Return) IsSuccess() bool {
	return r == SUCCESS
}

// IsAPIUnavailable reports whether the return code means the call could not be made because the
// shared library, symbol, or driver is unavailable or version-mismatched.
func (r Return) IsAPIUnavailable() bool {
	switch r {
	case ERROR_LIBRARY_NOT_FOUND, ERROR_FUNCTION_NOT_FOUND,
		ERROR_DRIVER_NOT_LOADED, ERROR_LIB_RM_VERSION_MISMATCH:
		return true
	}
	return false
}

// String returns the string representation of a Return code.
func (r Return) String() string {
	return r.Error()
}

// Error implements error for Return codes.
func (r Return) Error() string {
	switch r {
	case SUCCESS:
		return "SUCCESS"
	case ERROR_UNINITIALIZED:
		return "UNINITIALIZED"
	case ERROR_INVALID_ARGUMENT:
		return "INVALID_ARGUMENT"
	case ERROR_NOT_SUPPORTED:
		return "NOT_SUPPORTED"
	case ERROR_NO_PERMISSION:
		return "NO_PERMISSION"
	case ERROR_ALREADY_INITIALIZED:
		return "ALREADY_INITIALIZED"
	case ERROR_NOT_FOUND:
		return "NOT_FOUND"
	case ERROR_INSUFFICIENT_SIZE:
		return "INSUFFICIENT_SIZE"
	case ERROR_INSUFFICIENT_POWER:
		return "INSUFFICIENT_POWER"
	case ERROR_DRIVER_NOT_LOADED:
		return "DRIVER_NOT_LOADED"
	case ERROR_TIMEOUT:
		return "TIMEOUT"
	case ERROR_IRQ_ISSUE:
		return "IRQ_ISSUE"
	case ERROR_LIBRARY_NOT_FOUND:
		return "LIBRARY_NOT_FOUND"
	case ERROR_FUNCTION_NOT_FOUND:
		return "FUNCTION_NOT_FOUND"
	case ERROR_CORRUPTED_INFOROM:
		return "CORRUPTED_INFOROM"
	case ERROR_XPU_IS_LOST:
		return "XPU_IS_LOST"
	case ERROR_RESET_REQUIRED:
		return "RESET_REQUIRED"
	case ERROR_OPERATING_SYSTEM:
		return "OPERATING_SYSTEM"
	case ERROR_LIB_RM_VERSION_MISMATCH:
		return "LIB_RM_VERSION_MISMATCH"
	case ERROR_IN_USE:
		return "IN_USE"
	case ERROR_MEMORY:
		return "MEMORY"
	case ERROR_NO_DATA:
		return "NO_DATA"
	case ERROR_VXPU_ECC_NOT_SUPPORTED:
		return "VXPU_ECC_NOT_SUPPORTED"
	case ERROR_INSUFFICIENT_RESOURCES:
		return "INSUFFICIENT_RESOURCES"
	case ERROR_FREQ_NOT_SUPPORTED:
		return "FREQ_NOT_SUPPORTED"
	case ERROR_UNKNOWN:
		return "UNKNOWN"
	default:
		return fmt.Sprintf("unknown return value: %d", r)
	}
}
