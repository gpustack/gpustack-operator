// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package brml

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gpustack.ai/gpustack/binding"
)

const (
	// ERROR_FUNCTION_NOT_FOUND indicates a required BRML symbol is absent from the loaded library.
	ERROR_FUNCTION_NOT_FOUND Return = -999
	// ERROR_LIBRARY_NOT_FOUND indicates the BRML shared library could not be loaded.
	ERROR_LIBRARY_NOT_FOUND Return = -1000
)

var defaultLibNames = []string{
	"libbiren-ml.so.1",
	"libbiren-ml.so",
}

var candidateLibPaths = []string{
	"/usr/local/birensupa/driver/biren-smi/lib/libbiren-ml.so.1",
	"libbiren-ml.so.1",
	"libbiren-ml.so",
	"/host/usr/local/birensupa/driver/biren-smi/lib/libbiren-ml.so.1",
	"/host/usr/lib/libbiren-ml.so.1",
	"/host/usr/lib64/libbiren-ml.so.1",
}

// BRML wraps dynamic loading and calls to the Biren Management Library (libbiren-ml.so.1).
type BRML struct {
	so binding.Library
}

func resolveLibraryPaths(libPathEnv string) []string {
	var soPaths []string

	if override := strings.TrimSpace(libPathEnv); override != "" {
		if info, err := os.Stat(override); err == nil && info.IsDir() {
			for _, name := range defaultLibNames {
				soPaths = append(soPaths, filepath.Join(override, name))
			}
		} else {
			soPaths = append(soPaths, override)
		}
	}

	soPaths = append(soPaths, candidateLibPaths...)
	return soPaths
}

// New creates a BRML instance configured to search BRML_LIB_PATH and standard Biren library paths.
func New(opts ...binding.LibraryOption) *BRML {
	so := binding.NewLibrary(resolveLibraryPaths(os.Getenv("BRML_LIB_PATH")), opts...)
	return NewWithLibrary(so)
}

// NewWithLibrary creates a BRML instance backed by the provided binding.Library.
func NewWithLibrary(so binding.Library) *BRML {
	return &BRML{so: so}
}

// Path returns the resolved shared library path configured for this handle.
func (l *BRML) Path() string {
	return l.so.Path()
}

// Init loads libbiren-ml.so.1 and initializes the BRML runtime.
func (l *BRML) Init() Return {
	if err := l.so.Load(); err != nil {
		return ERROR_LIBRARY_NOT_FOUND
	}
	if l.so.Lookup("brmlInit") != nil {
		_ = l.so.Unload()
		return ERROR_FUNCTION_NOT_FOUND
	}

	ret := brmlInit()
	if !ret.IsSuccess() {
		_ = l.so.Unload()
	}
	return ret
}

// Shutdown shuts down the BRML runtime and unloads libbiren-ml.so.1.
func (l *BRML) Shutdown() Return {
	if l.so.Lookup("brmlShutdown") != nil {
		return ERROR_FUNCTION_NOT_FOUND
	}

	ret := brmlShutdown()
	if !ret.IsSuccess() {
		return ret
	}
	if err := l.so.Unload(); err != nil {
		return ERROR_UNKNOWN
	}
	return ret
}

// ErrorString resolves a human-readable description for a BRML return code via brmlErrorString when
// available, falling back to the local return code string representation.
func (l *BRML) ErrorString(r Return) string {
	if l.so.Lookup("brmlErrorString") == nil {
		if s := brmlErrorString(r); s != "" {
			return s
		}
	}
	return r.Error()
}

// SystemGetDriverVersion retrieves the Biren graphics driver version string.
func (l *BRML) SystemGetDriverVersion() (string, Return) {
	if l.so.Lookup("brmlSystemGetDriverVersion") != nil {
		return "", ERROR_FUNCTION_NOT_FOUND
	}

	version := make([]byte, SYSTEM_DRIVER_VERSION_BUFFER_SIZE)
	ret := brmlSystemGetDriverVersion(&version[0], SYSTEM_DRIVER_VERSION_BUFFER_SIZE)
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
		ERROR_DRIVER_NOT_LOADED, ERROR_DRIVER_VERSION_MISMATCH:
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
	return defaultErrorStringFunc(r)
}

func defaultErrorStringFunc(r Return) string {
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
	case ERROR_NOT_FOUND:
		return "NOT_FOUND"
	case ERROR_INSUFFICIENT_SIZE:
		return "INSUFFICIENT_SIZE"
	case ERROR_DRIVER_NOT_LOADED:
		return "DRIVER_NOT_LOADED"
	case ERROR_TIMEOUT:
		return "TIMEOUT"
	case ERROR_UNEXPECTED_DATA:
		return "UNEXPECTED_DATA"
	case ERROR_UNEXPECTED_SIZE:
		return "UNEXPECTED_SIZE"
	case ERROR_NO_DATA:
		return "NO_DATA"
	case ERROR_INSUFFICIENT_RESOURCES:
		return "INSUFFICIENT_RESOURCES"
	case ERROR_FILE_ERROR:
		return "FILE_ERROR"
	case ERROR_INTERRUPT:
		return "INTERRUPT"
	case ERROR_BUSY:
		return "BUSY"
	case ERROR_DRIVER_VERSION_MISMATCH:
		return "DRIVER_VERSION_MISMATCH"
	case ERROR_IN_USE:
		return "IN_USE"
	case ERROR_UNKNOWN:
		return "UNKNOWN"
	case ERROR_FUNCTION_NOT_FOUND:
		return "FUNCTION_NOT_FOUND"
	case ERROR_LIBRARY_NOT_FOUND:
		return "LIBRARY_NOT_FOUND"
	default:
		return fmt.Sprintf("unknown return value: %d", r)
	}
}
