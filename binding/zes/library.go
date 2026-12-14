// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package zes

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/dl"
	"gpustack.ai/gpustack/pkg/utils/osx"
)

const (
	// ZE_RESULT_ERROR_FUNCTION_NOT_FOUND indicates a required Level Zero Sysman symbol is absent.
	ZE_RESULT_ERROR_FUNCTION_NOT_FOUND Return = -99998
	// ZE_RESULT_ERROR_LIBRARY_NOT_FOUND indicates libze_loader.so.1 could not be loaded.
	ZE_RESULT_ERROR_LIBRARY_NOT_FOUND Return = -99999

	// ZE_DEVICE_FLAG_INTEGRATED matches ze_device_properties_t.flags bit 0 (integrated GPU).
	ZE_DEVICE_FLAG_INTEGRATED = 1 << 0
	// ZE_DEVICE_FLAG_SUBDEVICE matches ze_device_properties_t.flags bit 1 (sub-device/tile).
	ZE_DEVICE_FLAG_SUBDEVICE = 1 << 1
)

var defaultLibNames = []string{
	"libze_loader.so.1",
	"libze_loader.so",
}

// ZES wraps dynamic loading and calls to the Level Zero Sysman library (libze_loader.so.1).
type ZES struct {
	mu          sync.Mutex
	so          binding.Library
	initialized bool
	initFn      func(InitFlags) Return
}

// defaultLoadFlags keeps libze_loader.so.1 mapped for the lifetime of the process because
// Level Zero has no zesShutdown API and dlclosing an initialized loader can leave dangling state.
const defaultLoadFlags = dl.RTLD_LAZY | dl.RTLD_GLOBAL | dl.RTLD_NODELETE

// resolveLibraryPaths builds candidate paths in precedence order:
// ZE_LOADER_LIB_PATH (explicit file or directory), LD_LIBRARY_PATH directories,
// and default dynamic loader names.
func resolveLibraryPaths(loaderEnv, ldLibraryPath string) []string {
	var soPaths []string

	if override := strings.TrimSpace(loaderEnv); override != "" {
		absOverride := toAbsPath(override)
		if info, err := os.Stat(absOverride); err == nil {
			if info.IsDir() {
				for _, name := range defaultLibNames {
					candidate := filepath.Join(absOverride, name)
					if osx.Exists(candidate) {
						soPaths = append(soPaths, candidate)
					}
				}
			} else {
				soPaths = append(soPaths, absOverride)
			}
		}
	}

	if ldLibraryPath != "" {
		for _, dir := range strings.Split(ldLibraryPath, ":") {
			dir = strings.TrimSpace(dir)
			if dir == "" {
				continue
			}
			absDir := toAbsPath(dir)
			for _, name := range defaultLibNames {
				candidate := filepath.Join(absDir, name)
				if osx.Exists(candidate) {
					soPaths = append(soPaths, candidate)
				}
			}
		}
	}

	soPaths = append(soPaths, defaultLibNames...)
	return soPaths
}

func toAbsPath(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// New creates a new ZES library handle configured to dynamically load libze_loader.so.1
// with RTLD_LAZY | RTLD_GLOBAL | RTLD_NODELETE.
func New(opts ...binding.LibraryOption) *ZES {
	soPaths := resolveLibraryPaths(
		os.Getenv("ZE_LOADER_LIB_PATH"),
		os.Getenv("LD_LIBRARY_PATH"),
	)

	// Prepended so a caller explicitly specifying WithLibraryLoadFlags can still override.
	opts = append(
		[]binding.LibraryOption{
			binding.WithLibraryLoadFlags(defaultLoadFlags),
		},
		opts...,
	)

	so := binding.NewLibrary(soPaths, opts...)
	return newWithLibrary(so, zesInit)
}

func newWithLibrary(so binding.Library, initFn func(InitFlags) Return) *ZES {
	return &ZES{
		so:     so,
		initFn: initFn,
	}
}

// Path returns the resolved shared library path configured for this handle.
func (l *ZES) Path() string {
	return l.so.Path()
}

// Init loads libze_loader.so.1 and initializes Level Zero Sysman with default flags (0).
func (l *ZES) Init() Return {
	return l.InitWithFlags(0)
}

// InitWithFlags loads libze_loader.so.1 and initializes Level Zero Sysman with the given flags.
// Once initialization succeeds, subsequent calls return ZE_RESULT_SUCCESS without re-initializing.
func (l *ZES) InitWithFlags(flags uint32) Return {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.initialized {
		return ZE_RESULT_SUCCESS
	}

	if err := l.so.Load(); err != nil {
		return ZE_RESULT_ERROR_LIBRARY_NOT_FOUND
	}
	if l.so.Lookup("zesInit") != nil {
		return ZE_RESULT_ERROR_FUNCTION_NOT_FOUND
	}

	ret := l.initFn(InitFlags(flags))
	if ret.IsSuccess() {
		l.initialized = true
	}
	return ret
}

// Shutdown is a safe no-op once zesInit has succeeded. Level Zero has no zesShutdown API,
// so libze_loader.so.1 is intentionally kept loaded (RTLD_NODELETE) and Unload is never called
// after initialization succeeds.
func (l *ZES) Shutdown() Return {
	l.mu.Lock()
	defer l.mu.Unlock()

	return ZE_RESULT_SUCCESS
}

// IsSuccess returns true if the Return value indicates success.
func (r Return) IsSuccess() bool {
	return r == ZE_RESULT_SUCCESS
}

// IsAPIUnavailable reports whether the Return says the call could not be made at all, because the
// loaded library or the installed driver does not offer it: the shared object is absent, the symbol
// is missing from it, an external driver dependency is unavailable, or library and driver versions
// are incompatible.
//
// It is false for codes a caller could act on differently (permissions, uninitialized state,
// invalid arguments) and for codes that are the driver's own answer about a device or feature,
// such as ZE_RESULT_ERROR_UNSUPPORTED_FEATURE or ZE_RESULT_ERROR_NOT_AVAILABLE.
func (r Return) IsAPIUnavailable() bool {
	switch r {
	case ZE_RESULT_ERROR_LIBRARY_NOT_FOUND,
		ZE_RESULT_ERROR_FUNCTION_NOT_FOUND,
		ZE_RESULT_ERROR_DEPENDENCY_UNAVAILABLE,
		ZE_RESULT_ERROR_UNSUPPORTED_VERSION:
		return true
	}
	return false
}

// String returns the string representation of a Return.
func (r Return) String() string {
	return r.Error()
}

// Error returns the string representation of a Return.
func (r Return) Error() string {
	return defaultErrorStringFunc(r)
}

func defaultErrorStringFunc(r Return) string {
	switch r {
	case ZE_RESULT_SUCCESS:
		return "ZE_RESULT_SUCCESS"
	case ZE_RESULT_NOT_READY:
		return "ZE_RESULT_NOT_READY"
	case ZE_RESULT_ERROR_DEVICE_LOST:
		return "ZE_RESULT_ERROR_DEVICE_LOST"
	case ZE_RESULT_ERROR_OUT_OF_HOST_MEMORY:
		return "ZE_RESULT_ERROR_OUT_OF_HOST_MEMORY"
	case ZE_RESULT_ERROR_OUT_OF_DEVICE_MEMORY:
		return "ZE_RESULT_ERROR_OUT_OF_DEVICE_MEMORY"
	case ZE_RESULT_ERROR_DEVICE_REQUIRES_RESET:
		return "ZE_RESULT_ERROR_DEVICE_REQUIRES_RESET"
	case ZE_RESULT_ERROR_DEVICE_IN_LOW_POWER_STATE:
		return "ZE_RESULT_ERROR_DEVICE_IN_LOW_POWER_STATE"
	case ZE_RESULT_ERROR_INSUFFICIENT_PERMISSIONS:
		return "ZE_RESULT_ERROR_INSUFFICIENT_PERMISSIONS"
	case ZE_RESULT_ERROR_NOT_AVAILABLE:
		return "ZE_RESULT_ERROR_NOT_AVAILABLE"
	case ZE_RESULT_ERROR_DEPENDENCY_UNAVAILABLE:
		return "ZE_RESULT_ERROR_DEPENDENCY_UNAVAILABLE"
	case ZE_RESULT_WARNING_DROPPED_DATA:
		return "ZE_RESULT_WARNING_DROPPED_DATA"
	case ZE_RESULT_ERROR_UNINITIALIZED:
		return "ZE_RESULT_ERROR_UNINITIALIZED"
	case ZE_RESULT_ERROR_UNSUPPORTED_VERSION:
		return "ZE_RESULT_ERROR_UNSUPPORTED_VERSION"
	case ZE_RESULT_ERROR_UNSUPPORTED_FEATURE:
		return "ZE_RESULT_ERROR_UNSUPPORTED_FEATURE"
	case ZE_RESULT_ERROR_INVALID_ARGUMENT:
		return "ZE_RESULT_ERROR_INVALID_ARGUMENT"
	case ZE_RESULT_ERROR_INVALID_NULL_HANDLE:
		return "ZE_RESULT_ERROR_INVALID_NULL_HANDLE"
	case ZE_RESULT_ERROR_HANDLE_OBJECT_IN_USE:
		return "ZE_RESULT_ERROR_HANDLE_OBJECT_IN_USE"
	case ZE_RESULT_ERROR_INVALID_NULL_POINTER:
		return "ZE_RESULT_ERROR_INVALID_NULL_POINTER"
	case ZE_RESULT_ERROR_INVALID_SIZE:
		return "ZE_RESULT_ERROR_INVALID_SIZE"
	case ZE_RESULT_ERROR_UNSUPPORTED_SIZE:
		return "ZE_RESULT_ERROR_UNSUPPORTED_SIZE"
	case ZE_RESULT_ERROR_UNSUPPORTED_ALIGNMENT:
		return "ZE_RESULT_ERROR_UNSUPPORTED_ALIGNMENT"
	case ZE_RESULT_ERROR_INVALID_ENUMERATION:
		return "ZE_RESULT_ERROR_INVALID_ENUMERATION"
	case ZE_RESULT_ERROR_UNSUPPORTED_ENUMERATION:
		return "ZE_RESULT_ERROR_UNSUPPORTED_ENUMERATION"
	case ZE_RESULT_ERROR_UNKNOWN:
		return "ZE_RESULT_ERROR_UNKNOWN"
	case ZE_RESULT_ERROR_FUNCTION_NOT_FOUND:
		return "ZE_RESULT_ERROR_FUNCTION_NOT_FOUND"
	case ZE_RESULT_ERROR_LIBRARY_NOT_FOUND:
		return "ZE_RESULT_ERROR_LIBRARY_NOT_FOUND"
	default:
		return fmt.Sprintf("unknown return value: 0x%x", uint32(r))
	}
}
