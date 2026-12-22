package rsmi

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gpustack.ai/gpustack/binding"
)

var (
	hygonDriverLibDir   = "/opt/hyhal/lib"
	hygonToolkitLibDirs = []string{
		"/opt/dtk/rocm_smi/lib",
		"/opt/dtk/.hyhal/rocm_smi/lib",
	}
	hygonVersionRoots = []string{
		"/opt/dtk",
		"/opt/hyhal",
	}
	defaultROCMHome = "/opt/rocm"
)

func resolveExplicitHome() string {
	for _, env := range []string{"ROCM_HOME", "ROCM_PATH"} {
		if v := os.Getenv(env); v != "" {
			return v
		}
	}
	return ""
}

func resolveHome() string {
	if v := resolveExplicitHome(); v != "" {
		return v
	}
	return defaultROCMHome
}

const (
	STATUS_FUNCTION_NOT_FOUND = -99998
	STATUS_LIBRARY_NOT_FOUND  = -99999
)

type RSMI struct {
	so binding.Library
}

// New creates a new RSMI library instance.
// It attempts to load the RSMI library from the system and sets up the function pointers for the RSMI API functions.
func New(opts ...binding.LibraryOption) *RSMI {
	so := binding.NewLibrary(libraryPaths(), opts...)

	return &RSMI{so: so}
}

func libraryPaths() []string {
	var soPaths []string

	if smiLibPath := os.Getenv("ROCM_SMI_LIB_PATH"); smiLibPath != "" {
		soPaths = append(soPaths,
			filepath.Join(smiLibPath, "librocm_smi64.so"),
		)
	}

	if s, err := os.Stat(hygonDriverLibDir); err == nil && s.IsDir() {
		soPaths = append(soPaths,
			filepath.Join(hygonDriverLibDir, "librocm_smi64.so"),
		)
	}

	soPaths = append(soPaths, "librocm_smi64.so")

	for _, soPathDir := range hygonToolkitLibDirs {
		if s, err := os.Stat(soPathDir); err == nil && s.IsDir() {
			soPaths = append(soPaths,
				filepath.Join(soPathDir, "librocm_smi64.so"),
			)
		}
	}

	home := resolveHome()
	if s, err := os.Stat(home); err == nil && s.IsDir() {
		soPaths = append(soPaths,
			filepath.Join(home, "lib", "librocm_smi64.so"),
			filepath.Join(home, "rocm_smi", "lib", "librocm_smi64.so"),
		)
	}

	return soPaths
}

// Init initializes the RSMI library.
func (l *RSMI) Init() Return {
	if err := l.so.Load(); err != nil {
		return STATUS_LIBRARY_NOT_FOUND
	}
	if l.so.Lookup("rsmi_init") != nil {
		return STATUS_FUNCTION_NOT_FOUND
	}
	return rsmiInit(uint64(INIT_FLAG_ALL_GPUS))
}

// InitWithFlags initializes the RSMI library with the specified flags.
func (l *RSMI) InitWithFlags(flags uint64) Return {
	if err := l.so.Load(); err != nil {
		return STATUS_LIBRARY_NOT_FOUND
	}
	if l.so.Lookup("rsmi_init") != nil {
		return STATUS_FUNCTION_NOT_FOUND
	}
	return rsmiInit(flags)
}

// Shutdown shuts down the RSMI library and unloads the library from memory.
func (l *RSMI) Shutdown() Return {
	if l.so.Lookup("rsmi_shut_down") != nil {
		return STATUS_FUNCTION_NOT_FOUND
	}

	ret := rsmiShutDown()
	if !ret.IsSuccess() {
		return ret
	}
	if err := l.so.Unload(); err != nil {
		return STATUS_LIBRARY_NOT_FOUND
	}
	return ret
}

// GetROCMVersion attempts to read the ROCM or DTK version from known file paths and returns it as a string.
func (l *RSMI) GetROCMVersion() (string, Return) {
	candidates := make([]string, 0, len(hygonVersionRoots)+2)
	candidates = append(candidates, resolveExplicitHome())
	candidates = append(candidates, hygonVersionRoots...)
	candidates = append(candidates, defaultROCMHome)

	roots := make([]string, 0, len(candidates))
	for _, r := range candidates {
		if r != "" && !slices.Contains(roots, r) {
			roots = append(roots, r)
		}
	}

	versionFiles := []string{"version", "version-rocm", "version-dev", "version-libs"}
	for _, root := range roots {
		for _, base := range []string{root, filepath.Dir(root)} {
			for _, name := range versionFiles {
				path := filepath.Join(base, ".info", name)
				s, err := os.Stat(path)
				if err != nil || !s.Mode().IsRegular() {
					continue
				}
				c, err := os.ReadFile(path)
				if err != nil {
					continue
				}
				if ver := strings.TrimSpace(string(c)); ver != "" {
					return ver, STATUS_SUCCESS
				}
			}
		}
	}
	return "", STATUS_NOT_FOUND
}

// IsSuccess returns true if the Return value indicates success.
func (r Return) IsSuccess() bool {
	return r == STATUS_SUCCESS
}

// IsAPIUnavailable reports whether the Return says the call could not be made at all, because the
// loaded library or the installed driver does not offer it: the shared object is absent, the symbol
// is missing from it, or the library and the driver are version-incompatible as a pair.
//
// It is false for every code a caller could act on differently — another struct version, another
// device, different permissions — and for every code that is the driver's own answer about a
// device, STATUS_NOT_SUPPORTED above all.
func (r Return) IsAPIUnavailable() bool {
	switch r {
	case STATUS_LIBRARY_NOT_FOUND, STATUS_FUNCTION_NOT_FOUND,
		STATUS_DRIVER_NOT_LOADED, STATUS_NOT_YET_IMPLEMENTED:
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
	case STATUS_SUCCESS:
		return "SUCCESS"
	case STATUS_INVALID_ARGS:
		return "INVALID_ARGS"
	case STATUS_NOT_SUPPORTED:
		return "NOT_SUPPORTED"
	case STATUS_FILE_ERROR:
		return "FILE_ERROR"
	case STATUS_PERMISSION:
		return "PERMISSION"
	case STATUS_OUT_OF_RESOURCES:
		return "OUT_OF_RESOURCES"
	case STATUS_INTERNAL_EXCEPTION:
		return "INTERNAL_EXCEPTION"
	case STATUS_INPUT_OUT_OF_BOUNDS:
		return "INPUT_OUT_OF_BOUNDS"
	case STATUS_INIT_ERROR:
		return "INIT_ERROR"
	case STATUS_NOT_YET_IMPLEMENTED:
		return "NOT_YET_IMPLEMENTED"
	case STATUS_NOT_FOUND:
		return "NOT_FOUND"
	case STATUS_INSUFFICIENT_SIZE:
		return "INSUFFICIENT_SIZE"
	case STATUS_INTERRUPT:
		return "INTERRUPT"
	case STATUS_UNEXPECTED_SIZE:
		return "UNEXPECTED_SIZE"
	case STATUS_NO_DATA:
		return "NO_DATA"
	case STATUS_UNEXPECTED_DATA:
		return "UNEXPECTED_DATA"
	case STATUS_BUSY:
		return "BUSY"
	case STATUS_REFCOUNT_OVERFLOW:
		return "REFCOUNT_OVERFLOW"
	case STATUS_DIRECTORY_NOT_FOUND:
		return "DIRECTORY_NOT_FOUND"
	case STATUS_SETTING_UNAVAILABLE:
		return "SETTING_UNAVAILABLE"
	case STATUS_AMDGPU_RESTART_ERR:
		return "AMDGPU_RESTART_ERR"
	case STATUS_DRIVER_NOT_LOADED:
		return "DRIVER_NOT_LOADED"
	case STATUS_IPC_ERROR:
		return "IPC_ERROR"
	case STATUS_FUNCTION_NOT_FOUND:
		return "FUNCTION_NOT_FOUND"
	case STATUS_LIBRARY_NOT_FOUND:
		return "LIBRARY_NOT_FOUND"
	default:
		return fmt.Sprintf("unknown return value: %d", r)
	}
}
