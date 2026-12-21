// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package dlml

import (
	"fmt"

	"gpustack.ai/gpustack/binding"
)

// DLML wraps the dynamically loaded Denglin management library (libdlml.so).
type DLML struct {
	so binding.Library
}

// New creates a DLML instance configured to load libdlml.so through the dynamic linker search path.
// On Denglin worker nodes, the dlrt container runtime injects libdlml.so into the container's
// standard library directories (/usr/lib, /usr/lib64).
func New(opts ...binding.LibraryOption) *DLML {
	so := binding.NewLibrary([]string{"libdlml.so"}, opts...)
	return NewWithLibrary(so)
}

// NewWithLibrary creates a DLML instance backed by the provided binding.Library.
func NewWithLibrary(so binding.Library) *DLML {
	return &DLML{so: so}
}

// Init loads libdlml.so and initializes the DLML runtime.
func (l *DLML) Init() Return {
	if err := l.so.Load(); err != nil {
		return ERROR_LIBRARY_NOT_FOUND
	}
	if l.so.Lookup("nvmlInit_v2") != nil {
		return ERROR_FUNCTION_NOT_FOUND
	}

	return nvmlInit_v2()
}

// Shutdown shuts down the DLML runtime and unloads libdlml.so.
func (l *DLML) Shutdown() Return {
	if l.so.Lookup("nvmlShutdown") != nil {
		return ERROR_FUNCTION_NOT_FOUND
	}

	ret := nvmlShutdown()
	if !ret.IsSuccess() {
		return ret
	}
	if err := l.so.Unload(); err != nil {
		return ERROR_UNKNOWN
	}
	return ret
}

// SystemGetDriverVersion retrieves the Denglin driver version string.
func (l *DLML) SystemGetDriverVersion() (string, Return) {
	if l.so.Lookup("nvmlSystemGetDriverVersion") != nil {
		return "", ERROR_FUNCTION_NOT_FOUND
	}

	version := make([]byte, SYSTEM_DRIVER_VERSION_BUFFER_SIZE)
	ret := nvmlSystemGetDriverVersion(&version[0], SYSTEM_DRIVER_VERSION_BUFFER_SIZE)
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
	case ERROR_GPU_IS_LOST:
		return "GPU_IS_LOST"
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
	case ERROR_VGPU_ECC_NOT_SUPPORTED:
		return "VGPU_ECC_NOT_SUPPORTED"
	case ERROR_INSUFFICIENT_RESOURCES:
		return "INSUFFICIENT_RESOURCES"
	case ERROR_FREQ_NOT_SUPPORTED:
		return "FREQ_NOT_SUPPORTED"
	case ERROR_ARGUMENT_VERSION_MISMATCH:
		return "ARGUMENT_VERSION_MISMATCH"
	case ERROR_DEPRECATED:
		return "DEPRECATED"
	case ERROR_NOT_READY:
		return "NOT_READY"
	case ERROR_GPU_NOT_FOUND:
		return "GPU_NOT_FOUND"
	case ERROR_INVALID_STATE:
		return "INVALID_STATE"
	case ERROR_UNKNOWN:
		return "UNKNOWN"
	default:
		return fmt.Sprintf("unknown return value: %d", r)
	}
}
