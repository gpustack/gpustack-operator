package modelstore

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// MaxKernelSourceFileBytes caps one plain-text kernel source file (1 MiB).
	MaxKernelSourceFileBytes int64 = 1 << 20
	// MaxKernelSourceTotalBytes caps the total output bytes of one /source response (16 MiB).
	MaxKernelSourceTotalBytes int64 = 16 << 20
	// DefaultKernelArtifactLicenseNotice is used for synthetic legacy v1 fixtures lacking LICENSE.
	DefaultKernelArtifactLicenseNotice = "Licensed under the Apache License, Version 2.0 (the \"License\");\n" +
		"you may not use this file except in compliance with the License.\n" +
		"You may obtain a copy of the License at\n\n" +
		"    http://www.apache.org/licenses/LICENSE-2.0\n\n" +
		"Unless required by applicable law or agreed to in writing, software\n" +
		"distributed under the License is distributed on an \"AS IS\" BASIS,\n" +
		"WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.\n" +
		"See the License for the specific language governing permissions and\n" +
		"limitations under the License.\n"
)

var (
	elfMagicBytes             = []byte{0x7f, 'E', 'L', 'F'}
	kernelSourceSlugPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	kernelSourceArchivePathRE = regexp.MustCompile(`^sources/[A-Za-z0-9][A-Za-z0-9._-]{0,127}\.(?:cu|hip|py)$`)
)

// KernelSourceEntry holds one verified plain-text kernel source file ready for text or tar.gz output.
type KernelSourceEntry struct {
	LocalKernelKey string
	// SourceRelPath is the verified tree-relative path (sources/<slug>.<ext> or
	// inherited/<hex8>/sources/<slug>.<ext>).
	SourceRelPath string
	// ArchiveRelPath is the normalized archive path under sources/<slug>.<ext>.
	ArchiveRelPath string
	Content        []byte
}

// IsValidKernelSourceSlug reports whether slug satisfies the allowlisted kernel source slug grammar.
func IsValidKernelSourceSlug(slug string) bool {
	return kernelSourceSlugPattern.MatchString(slug)
}

// IsValidKernelSourceExtension reports whether ext is one of ".cu", ".hip", or ".py".
func IsValidKernelSourceExtension(ext string) bool {
	switch ext {
	case ".cu", ".hip", ".py":
		return true
	default:
		return false
	}
}

// ValidatePlainTextKernelSource enforces that data is non-empty valid UTF-8 within maxBytes,
// contains no NUL bytes, and does not begin with ELF binary magic.
func ValidatePlainTextKernelSource(data []byte, maxBytes int64) error {
	if len(data) == 0 {
		return errors.New("kernel source file is empty")
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return fmt.Errorf("kernel source file (%d bytes) exceeds limit (%d bytes)", len(data), maxBytes)
	}
	if bytes.HasPrefix(data, elfMagicBytes) {
		return errors.New("kernel source file contains forbidden ELF binary magic")
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return errors.New("kernel source file contains forbidden NUL byte")
	}
	if !utf8.Valid(data) {
		return errors.New("kernel source file is not valid UTF-8")
	}
	return nil
}

// NormalizeKernelSourceArchivePaths populates deterministic, collision-free ArchiveRelPath values
// of the form "sources/<slug>.<ext>" on a cloned slice sorted by ascending LocalKernelKey.
func NormalizeKernelSourceArchivePaths(in []KernelSourceEntry) []KernelSourceEntry {
	out := make([]KernelSourceEntry, len(in))
	copy(out, in)
	slices.SortFunc(out, func(a, b KernelSourceEntry) int {
		return strings.Compare(a.LocalKernelKey, b.LocalKernelKey)
	})

	used := make(map[string]struct{}, len(out))
	// Reserve direct (non-inherited) paths first so inherited duplicates disambiguate cleanly.
	for i := range out {
		if out[i].ArchiveRelPath != "" && kernelSourceArchivePathRE.MatchString(out[i].ArchiveRelPath) {
			if _, dup := used[out[i].ArchiveRelPath]; !dup {
				used[out[i].ArchiveRelPath] = struct{}{}
				continue
			}
		}
		if strings.HasPrefix(out[i].SourceRelPath, "sources/") &&
			kernelSourceArchivePathRE.MatchString(out[i].SourceRelPath) {
			if _, dup := used[out[i].SourceRelPath]; !dup {
				out[i].ArchiveRelPath = out[i].SourceRelPath
				used[out[i].ArchiveRelPath] = struct{}{}
			}
		}
	}

	for i := range out {
		if out[i].ArchiveRelPath != "" {
			continue
		}
		rel := out[i].SourceRelPath
		hexTag := ""
		if strings.HasPrefix(rel, "inherited/") {
			rest := strings.TrimPrefix(rel, "inherited/")
			if tag, after, ok := strings.Cut(rest, "/"); ok && strings.HasPrefix(after, "sources/") {
				hexTag = tag
				rel = after
			}
		}
		if kernelSourceArchivePathRE.MatchString(rel) {
			if _, dup := used[rel]; !dup {
				out[i].ArchiveRelPath = rel
				used[rel] = struct{}{}
				continue
			}
		}
		base := path.Base(rel)
		ext := path.Ext(base)
		stem := strings.TrimSuffix(base, ext)
		if !IsValidKernelSourceExtension(ext) {
			ext = ".py"
		}
		if !kernelSourceSlugPattern.MatchString(stem) {
			stem = fmt.Sprintf("k%d", i+1)
		}
		suffix := hexTag
		if !kernelSourceSlugPattern.MatchString(suffix) {
			suffix = fmt.Sprintf("%d", i+1)
		}
		maxStem := 128 - 1 - len(suffix)
		if maxStem < 1 {
			suffix = fmt.Sprintf("%d", i+1)
			maxStem = 128 - 1 - len(suffix)
		}
		if len(stem) > maxStem {
			stem = stem[:maxStem]
		}
		candidate := "sources/" + stem + "_" + suffix + ext
		for n := 1; ; n++ {
			if _, dup := used[candidate]; !dup && kernelSourceArchivePathRE.MatchString(candidate) {
				out[i].ArchiveRelPath = candidate
				used[candidate] = struct{}{}
				break
			}
			altSuffix := fmt.Sprintf("%s_%d", suffix, n)
			ms := 128 - 1 - len(altSuffix)
			if ms < 1 {
				altSuffix = fmt.Sprintf("%d", n)
				ms = 128 - 1 - len(altSuffix)
			}
			s := stem
			if len(s) > ms {
				s = s[:ms]
			}
			candidate = "sources/" + s + "_" + altSuffix + ext
		}
	}

	return out
}

// WriteKernelSourcesText writes entries sorted by ascending LocalKernelKey in the human-readable
// streaming text format:
//
//	=== <localKernelKey> (<archiveSourceRelPath>) ===
//	<UTF-8 kernel source ending with \n>
func WriteKernelSourcesText(w io.Writer, entries []KernelSourceEntry) error {
	normalized := NormalizeKernelSourceArchivePaths(entries)
	for i, e := range normalized {
		if i > 0 {
			if _, err := io.WriteString(w, "\n"); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintf(w, "=== %s (%s) ===\n", e.LocalKernelKey, e.ArchiveRelPath); err != nil {
			return err
		}
		if _, err := w.Write(e.Content); err != nil {
			return err
		}
		if len(e.Content) == 0 || e.Content[len(e.Content)-1] != '\n' {
			if _, err := io.WriteString(w, "\n"); err != nil {
				return err
			}
		}
	}
	return nil
}

// WriteKernelSourcesTarGz writes a deterministic gzip-compressed tar archive containing
// dispatch-manifest.json, LICENSE, and sources/<slug>.<ext> sorted lexicographically.
func WriteKernelSourcesTarGz(
	w io.Writer, dispatchManifest, license []byte, entries []KernelSourceEntry,
) error {
	normalized := NormalizeKernelSourceArchivePaths(entries)
	slices.SortFunc(normalized, func(a, b KernelSourceEntry) int {
		return strings.Compare(a.ArchiveRelPath, b.ArchiveRelPath)
	})

	gw := gzip.NewWriter(w)
	gw.ModTime = time.Unix(0, 0)
	gw.OS = 255
	tw := tar.NewWriter(gw)

	writeFile := func(name string, data []byte) error {
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     name,
			Size:     int64(len(data)),
			Mode:     0o444,
			Uid:      0,
			Gid:      0,
			Uname:    "",
			Gname:    "",
			ModTime:  time.Unix(0, 0),
			Format:   tar.FormatPAX,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}

	if err := writeFile("dispatch-manifest.json", dispatchManifest); err != nil {
		_ = tw.Close()
		_ = gw.Close()
		return err
	}
	lic := license
	if len(lic) == 0 {
		lic = []byte(DefaultKernelArtifactLicenseNotice)
	}
	if err := writeFile("LICENSE", lic); err != nil {
		_ = tw.Close()
		_ = gw.Close()
		return err
	}
	for _, e := range normalized {
		if err := writeFile(e.ArchiveRelPath, e.Content); err != nil {
			_ = tw.Close()
			_ = gw.Close()
			return err
		}
	}
	if err := tw.Close(); err != nil {
		_ = gw.Close()
		return err
	}
	return gw.Close()
}
