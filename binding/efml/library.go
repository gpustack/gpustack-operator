// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package efml

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gpustack.ai/gpustack/binding"
)

const (
	// Mapped Return codes for efmlReturn_v1_t errors without a direct efmlReturn_t counterpart.
	// Offset by 1000 to avoid colliding with efmlReturn_t values (0..255).
	ERROR_NO_PERMISSION_V2             Return = 1004
	ERROR_NOT_FOUND_V2                 Return = 1006
	ERROR_INSUFFICIENT_SIZE_V2         Return = 1007
	ERROR_INSUFFICIENT_POWER_V2        Return = 1008
	ERROR_IRQ_ISSUE_V2                 Return = 1011
	ERROR_CORRUPTED_INFOROM_V2         Return = 1014
	ERROR_GCU_IS_LOST_V2               Return = 1015
	ERROR_RESET_REQUIRED_V2            Return = 1016
	ERROR_OPERATING_SYSTEM_V2          Return = 1017
	ERROR_IN_USE_V2                    Return = 1019
	ERROR_MEMORY_V2                    Return = 1020
	ERROR_NO_DATA_V2                   Return = 1021
	ERROR_VGCU_ECC_NOT_SUPPORTED_V2    Return = 1022
	ERROR_INSUFFICIENT_RESOURCES_V2    Return = 1023
	ERROR_FREQ_NOT_SUPPORTED_V2        Return = 1024
	ERROR_ARGUMENT_VERSION_MISMATCH_V2 Return = 1025
	ERROR_NOT_READY_V2                 Return = 1027
	ERROR_INVALID_STATE_V2             Return = 1029
	ERROR_UNKNOWN_V2                   Return = 1999
)

// defaultLibPaths orders versioned sonames ahead of unversioned libefml.so so
// binding.GetLibFromPaths Loop 2 never falls back to a -devel symlink on runtime-only nodes.
var defaultLibPaths = []string{
	"libefml.so.1",
	"libefml.so.2",
	"libefml.so",
	"/usr/lib/x86_64-linux-gnu/libefml.so.1",
	"/usr/lib/aarch64-linux-gnu/libefml.so.1",
	"/usr/lib/libefml.so.1",
	"/usr/lib64/libefml.so.1",
	"/usr/lib/x86_64-linux-gnu/libefml.so",
	"/usr/lib/aarch64-linux-gnu/libefml.so",
	"/usr/lib/libefml.so",
	"/usr/lib64/libefml.so",
	"/usr/lib/libefml-arm.so",
	"/usr/local/efsmi/libefml.so",
}

var defaultLibNames = []string{
	"libefml.so.1",
	"libefml.so.2",
	"libefml.so",
}

func resolveLibraryPaths(override string) []string {
	if trimmed := strings.TrimSpace(override); trimmed != "" {
		var paths []string
		if info, err := os.Stat(trimmed); err == nil && info.IsDir() {
			for _, name := range defaultLibNames {
				paths = append(paths, filepath.Join(trimmed, name))
			}
		} else {
			paths = append(paths, trimmed)
		}
		return append(paths, defaultLibPaths...)
	}
	return slices.Clone(defaultLibPaths)
}

// EFML wraps the dynamically loaded Enflame Management Library (libefml.so).
type EFML struct {
	so binding.Library
}

// New creates an EFML instance configured to load libefml.so through EFML_LIB_PATH (when set),
// versioned sonames, and standard multiarch / vendor paths.
func New(opts ...binding.LibraryOption) *EFML {
	so := binding.NewLibrary(resolveLibraryPaths(os.Getenv("EFML_LIB_PATH")), opts...)
	return NewWithLibrary(so)
}

// NewWithLibrary creates an EFML instance backed by the provided binding.Library.
func NewWithLibrary(so binding.Library) *EFML {
	return &EFML{so: so}
}

// Path returns the resolved shared library path configured for this EFML instance.
func (l *EFML) Path() string {
	return l.so.Path()
}

// Init loads libefml.so and initializes the native Efml runtime.
// Set noDriver to false for normal driver-backed hardware discovery.
func (l *EFML) Init(noDriver bool) Return {
	if err := l.so.Load(); err != nil {
		return ERROR_LIBRARY_NOT_FOUND
	}
	if l.so.Lookup("EfmlInit") != nil {
		_ = l.so.Unload()
		return ERROR_FUNCTION_NOT_FOUND
	}

	ret := efmlInit(noDriver)
	if !ret.IsSuccess() {
		_ = l.so.Unload()
	}
	return ret
}

// Shutdown shuts down the native Efml runtime and unloads libefml.so.
func (l *EFML) Shutdown() Return {
	if l.so.Lookup("EfmlShutdown") != nil {
		return ERROR_FUNCTION_NOT_FOUND
	}

	efmlShutdown()
	if err := l.so.Unload(); err != nil {
		return ERROR_FAIL
	}
	return SUCCESS
}

// Unload decrements the shared-library reference count without calling EfmlShutdown.
// Use Unload to pair with InitV2 in read-only probes that share a process with native EfmlInit.
func (l *EFML) Unload() Return {
	if err := l.so.Unload(); err != nil {
		return ERROR_FAIL
	}
	return SUCCESS
}

// InitV2 loads libefml.so and initializes the NVML-style efmlInit_v2 entry point when exported.
// Callers must pair a successful InitV2 with Unload to release the shared-library reference.
func (l *EFML) InitV2() Return {
	if err := l.so.Load(); err != nil {
		return ERROR_LIBRARY_NOT_FOUND
	}
	if l.so.Lookup("efmlInit_v2") != nil {
		_ = l.so.Unload()
		return ERROR_FUNCTION_NOT_FOUND
	}

	ret := toReturn(efmlInit_v2())
	if !ret.IsSuccess() {
		_ = l.so.Unload()
	}
	return ret
}

// ErrorString returns a human-readable description for r, consulting EfmlErrorString when exported
// and falling back to Return.Error otherwise.
func (l *EFML) ErrorString(r Return) string {
	if l.so.Lookup("EfmlErrorString") == nil {
		buf := make([]byte, MAX_CHAR_BUFF_LEN)
		if ret := efmlErrorString(r, &buf[0]); ret.IsSuccess() {
			if msg := strings.TrimSpace(string(buf[:clen(buf)])); msg != "" {
				return msg
			}
		}
	}
	return r.Error()
}

// GetDriverVer retrieves the Enflame kernel driver version string.
func (l *EFML) GetDriverVer() (string, Return) {
	if l.so.Lookup("EfmlGetDriverVer") != nil {
		return "", ERROR_FUNCTION_NOT_FOUND
	}

	ver := make([]byte, MAX_CHAR_BUFF_LEN)
	ret := efmlGetDriverVer(&ver[0])
	return string(ver[:clen(ver)]), ret
}

// GetDriverAccessPoint retrieves the sysfs base path exposed by the Enflame driver.
func (l *EFML) GetDriverAccessPoint() (string, Return) {
	if l.so.Lookup("EfmlGetDriverAccessPoint") != nil {
		return "", ERROR_FUNCTION_NOT_FOUND
	}

	ap := make([]byte, MAX_CHAR_BUFF_LEN)
	ret := efmlGetDriverAccessPoint(&ap[0])
	return string(ap[:clen(ap)]), ret
}

// GetDevCount retrieves the number of Enflame GCU devices enumerated by EfmlGetDevCount.
func (l *EFML) GetDevCount() (int, Return) {
	if l.so.Lookup("EfmlGetDevCount") != nil {
		return 0, ERROR_FUNCTION_NOT_FOUND
	}

	var count uint32
	ret := efmlGetDevCount(&count)
	return int(count), ret
}

// toReturn maps efmlReturn_v1_t codes into the unified Return error space so both native Efml*
// and NVML-style efml* APIs share consistent status checks without enum value collisions.
func toReturn(v ReturnV1) Return {
	switch v {
	case SUCCESS_V2:
		return SUCCESS
	case ERROR_UNINITIALIZED_V2:
		return ERROR_UNINITIALIZED
	case ERROR_INVALID_ARGUMENT_V2:
		return ERROR_INVALID_ARGUMENT
	case ERROR_NOT_SUPPORTED_V2:
		return ERROR_NOT_SUPPORTED
	case ERROR_DRIVER_NOT_LOADED_V2:
		return ERROR_DRIVER_NOT_LOADED
	case ERROR_TIMEOUT_V2:
		return ERROR_TIMEOUT
	case ERROR_LIBRARY_NOT_FOUND_V2:
		return ERROR_LIBRARY_NOT_FOUND
	case ERROR_FUNCTION_NOT_FOUND_V2:
		return ERROR_FUNCTION_NOT_FOUND
	case ERROR_LIB_RM_VERSION_MISMATCH:
		return ERROR_DRIVER_NOT_COMPATIBLE
	case ERROR_DEPRECATED:
		return ERROR_DEPRECATION
	case ERROR_GCU_NOT_FOUND:
		return ERROR_NO_DEVICE
	case ERROR_NO_PERMISSION:
		return ERROR_NO_PERMISSION_V2
	case ERROR_NOT_FOUND:
		return ERROR_NOT_FOUND_V2
	case ERROR_INSUFFICIENT_SIZE:
		return ERROR_INSUFFICIENT_SIZE_V2
	case ERROR_INSUFFICIENT_POWER:
		return ERROR_INSUFFICIENT_POWER_V2
	case ERROR_IRQ_ISSUE:
		return ERROR_IRQ_ISSUE_V2
	case ERROR_CORRUPTED_INFOROM:
		return ERROR_CORRUPTED_INFOROM_V2
	case ERROR_GCU_IS_LOST:
		return ERROR_GCU_IS_LOST_V2
	case ERROR_RESET_REQUIRED:
		return ERROR_RESET_REQUIRED_V2
	case ERROR_OPERATING_SYSTEM:
		return ERROR_OPERATING_SYSTEM_V2
	case ERROR_IN_USE:
		return ERROR_IN_USE_V2
	case ERROR_MEMORY:
		return ERROR_MEMORY_V2
	case ERROR_NO_DATA:
		return ERROR_NO_DATA_V2
	case ERROR_VGCU_ECC_NOT_SUPPORTED:
		return ERROR_VGCU_ECC_NOT_SUPPORTED_V2
	case ERROR_INSUFFICIENT_RESOURCES:
		return ERROR_INSUFFICIENT_RESOURCES_V2
	case ERROR_FREQ_NOT_SUPPORTED:
		return ERROR_FREQ_NOT_SUPPORTED_V2
	case ERROR_ARGUMENT_VERSION_MISMATCH:
		return ERROR_ARGUMENT_VERSION_MISMATCH_V2
	case ERROR_NOT_READY:
		return ERROR_NOT_READY_V2
	case ERROR_INVALID_STATE:
		return ERROR_INVALID_STATE_V2
	case ERROR_UNKNOWN:
		return ERROR_UNKNOWN_V2
	default:
		if v < 0 {
			return ERROR_UNKNOWN_V2
		}
		return Return(1000 + int32(v))
	}
}

// IsSuccess reports whether the return code indicates success.
func (r Return) IsSuccess() bool {
	return r == SUCCESS
}

// IsAPIUnavailable reports whether the return code means the call could not be made because the
// shared library, symbol, or driver is unavailable or version-mismatched.
func (r Return) IsAPIUnavailable() bool {
	switch r {
	case ERROR_LIBRARY_NOT_FOUND,
		ERROR_FUNCTION_NOT_FOUND,
		ERROR_DRIVER_NOT_LOADED,
		ERROR_OPEN_DRIVER_VERSION,
		ERROR_DRIVER_NOT_COMPATIBLE:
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
	case ERROR_LIBRARY_NOT_FOUND:
		return "LIBRARY_NOT_FOUND"
	case ERROR_INVALID_ERROR_CODE:
		return "INVALID_ERROR_CODE"
	case ERROR_DRIVER_NOT_LOADED:
		return "DRIVER_NOT_LOADED"
	case ERROR_GCU_LARE_PORT_NUMBER_ERR:
		return "GCU_LARE_PORT_NUMBER_ERR"
	case ERROR_INVALID_INPUT:
		return "INVALID_INPUT"
	case ERROR_FUNCTION_NOT_FOUND:
		return "FUNCTION_NOT_FOUND"
	case ERROR_OPEN_DRIVER_VERSION:
		return "OPEN_DRIVER_VERSION"
	case ERROR_DRIVER_NOT_COMPATIBLE:
		return "DRIVER_NOT_COMPATIBLE"
	case ERROR_NO_DEVICE:
		return "NO_DEVICE"
	case ERROR_DEPRECATION:
		return "DEPRECATION"
	case ERROR_TIMEOUT:
		return "TIMEOUT"
	case ERROR_FAIL:
		return "FAIL"
	case ERROR_MAX:
		return "MAX"
	case ERROR_NO_PERMISSION_V2:
		return "NO_PERMISSION"
	case ERROR_NOT_FOUND_V2:
		return "NOT_FOUND"
	case ERROR_INSUFFICIENT_SIZE_V2:
		return "INSUFFICIENT_SIZE"
	case ERROR_INSUFFICIENT_POWER_V2:
		return "INSUFFICIENT_POWER"
	case ERROR_IRQ_ISSUE_V2:
		return "IRQ_ISSUE"
	case ERROR_CORRUPTED_INFOROM_V2:
		return "CORRUPTED_INFOROM"
	case ERROR_GCU_IS_LOST_V2:
		return "GCU_IS_LOST"
	case ERROR_RESET_REQUIRED_V2:
		return "RESET_REQUIRED"
	case ERROR_OPERATING_SYSTEM_V2:
		return "OPERATING_SYSTEM"
	case ERROR_IN_USE_V2:
		return "IN_USE"
	case ERROR_MEMORY_V2:
		return "MEMORY"
	case ERROR_NO_DATA_V2:
		return "NO_DATA"
	case ERROR_VGCU_ECC_NOT_SUPPORTED_V2:
		return "VGCU_ECC_NOT_SUPPORTED"
	case ERROR_INSUFFICIENT_RESOURCES_V2:
		return "INSUFFICIENT_RESOURCES"
	case ERROR_FREQ_NOT_SUPPORTED_V2:
		return "FREQ_NOT_SUPPORTED"
	case ERROR_ARGUMENT_VERSION_MISMATCH_V2:
		return "ARGUMENT_VERSION_MISMATCH"
	case ERROR_NOT_READY_V2:
		return "NOT_READY"
	case ERROR_INVALID_STATE_V2:
		return "INVALID_STATE"
	case ERROR_UNKNOWN_V2:
		return "UNKNOWN"
	default:
		return fmt.Sprintf("unknown return value: %d", r)
	}
}
