package deviceplugin

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/pkg/utils/hostfs"
)

const (
	rdmaDriverConfFile = "rdma_devices.conf"

	// rdmaDriverConfigMaxBytes bounds host rdma_devices.conf and collection list reads.
	rdmaDriverConfigMaxBytes int64 = 256 << 10

	huaweiUBRDMAVendorID uint64 = 0xcc08
	huaweiUBRDMADeviceID uint64 = 0x8200
)

var (
	// rdmaDriverConfigDirs are checked in order for the first readable regular rdma_devices.conf.
	rdmaDriverConfigDirs = []string{
		"/usr/local/Ascend/Ascend-Docker-Runtime",
		"/etc/ascend-docker-runtime.d",
	}

	// rdmaDriverAllowedPrefixes restricts host RDMA user-space verbs provider mounts to
	// standard Linux library and verbs/Ascend driver directories so host config entries
	// cannot expose unrelated host files (such as /etc/shadow or /root) into containers.
	rdmaDriverAllowedPrefixes = []string{
		"/lib/",
		"/lib64/",
		"/usr/lib/",
		"/usr/lib64/",
		"/usr/local/lib/",
		"/usr/local/lib64/",
		"/etc/libibverbs.d/",
		"/usr/local/Ascend/",
		"/etc/ascend-docker-runtime.d/",
	}

	// builtinHuaweiUBRDMADriverPaths are the standard hrn5 user-space verbs provider paths
	// used as a per-device fallback for vendor 0xcc08, device 0x8200 when host config has no rule.
	builtinHuaweiUBRDMADriverPaths = []string{
		"/etc/libibverbs.d/hrn5.driver",
		"/usr/lib64/libibverbs/libhrn5-rdmav34.so",
		"/usr/lib64/libhrn5-rdmav34.so",
		"/usr/lib64/libhrn5.so",
		"/usr/lib64/libhrn5.so.1",
		"/usr/lib64/libibv_extend.so",
		"/usr/lib64/libibv_extend.so.4",
		"/usr/lib64/libibv_extend.so.4.2.0",
		"/usr/lib64/libc_sec.so",
	}
)

type rdmaHardwareID struct {
	vendor       uint64
	device       uint64
	classCode    uint64
	hasClassCode bool
}

type rdmaMatchField struct {
	wildcard bool
	value    uint64
}

type rdmaMatchTriple struct {
	vendor    rdmaMatchField
	device    rdmaMatchField
	classCode rdmaMatchField
}

func (t rdmaMatchTriple) matches(id rdmaHardwareID) bool {
	if !t.vendor.wildcard && t.vendor.value != id.vendor {
		return false
	}
	if !t.device.wildcard && t.device.value != id.device {
		return false
	}
	if !t.classCode.wildcard {
		if !id.hasClassCode || t.classCode.value != id.classCode {
			return false
		}
	}
	return true
}

func (t rdmaMatchTriple) specificity() int {
	n := 0
	if !t.vendor.wildcard {
		n++
	}
	if !t.device.wildcard {
		n++
	}
	if !t.classCode.wildcard {
		n++
	}
	return n
}

type rdmaDriverRule struct {
	triple     rdmaMatchTriple
	collection string
}

type rdmaDriverConfig struct {
	dir   string
	rules []rdmaDriverRule
}

// parseHexUint64 normalizes a hex string by trimming whitespace, stripping an optional
// 0x/0X prefix, and parsing as an unsigned base-16 integer.
func parseHexUint64(raw string) (uint64, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "0x")
	s = strings.TrimPrefix(s, "0X")
	if s == "" {
		return 0, errors.New("empty hex value")
	}
	return strconv.ParseUint(s, 16, 64)
}

func parseRDMAMatchField(raw string) (rdmaMatchField, error) {
	if raw == "*" {
		return rdmaMatchField{wildcard: true}, nil
	}
	v, err := parseHexUint64(raw)
	if err != nil {
		return rdmaMatchField{}, err
	}
	return rdmaMatchField{value: v}, nil
}

// isValidRDMADriverCollection validates collection names against ^[A-Za-z][A-Za-z0-9_-]{0,63}$.
func isValidRDMADriverCollection(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLetter {
				return false
			}
			continue
		}
		if !isLetter && !isDigit && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// readRDMAHardwareID reads an HCA's parent hardware vendor, device, and optional class_code
// attributes under <realRoot>/class/infiniband/<hca>/device/ while enforcing root containment.
func readRDMAHardwareID(logger klog.Logger, realRoot, hca string) (rdmaHardwareID, bool, error) {
	if hca == "" || hca == "." || hca == ".." || strings.ContainsAny(hca, "/\\") {
		return rdmaHardwareID{}, false, fmt.Errorf("invalid RDMA device name %q", hca)
	}

	anchor := filepath.Join(realRoot, sysfsInfinibandDir, hca, "device")
	parentDir, err := resolveInside(realRoot, anchor)
	if err != nil {
		if isOutsideRoot(err) {
			return rdmaHardwareID{}, false, err
		}
		if os.IsNotExist(err) && !presentNoFollow(anchor) && !danglingClassEntry(realRoot, hca) {
			return rdmaHardwareID{}, false, nil
		}
		return rdmaHardwareID{}, false, fmt.Errorf("resolve hardware parent for %q: %w", hca, err)
	}

	vendorPath := filepath.Join(parentDir, "vendor")
	vendorRaw, err := readAttr(realRoot, vendorPath)
	if err != nil {
		if isOutsideRoot(err) {
			return rdmaHardwareID{}, false, err
		}
		if os.IsNotExist(err) && !presentNoFollow(vendorPath) {
			return rdmaHardwareID{}, false, nil
		}
		return rdmaHardwareID{}, false, fmt.Errorf("read vendor for %q: %w", hca, err)
	}
	vendorVal, err := parseHexUint64(vendorRaw)
	if err != nil {
		return rdmaHardwareID{}, false, fmt.Errorf("parse vendor %q for %q: %w", vendorRaw, hca, err)
	}

	devicePath := filepath.Join(parentDir, "device")
	deviceRaw, err := readAttr(realRoot, devicePath)
	if err != nil {
		if isOutsideRoot(err) {
			return rdmaHardwareID{}, false, err
		}
		if os.IsNotExist(err) && !presentNoFollow(devicePath) {
			return rdmaHardwareID{}, false, nil
		}
		return rdmaHardwareID{}, false, fmt.Errorf("read device for %q: %w", hca, err)
	}
	deviceVal, err := parseHexUint64(deviceRaw)
	if err != nil {
		return rdmaHardwareID{}, false, fmt.Errorf("parse device %q for %q: %w", deviceRaw, hca, err)
	}

	id := rdmaHardwareID{
		vendor: vendorVal,
		device: deviceVal,
	}

	classCodePath := filepath.Join(parentDir, "class_code")
	classRaw, err := readAttr(realRoot, classCodePath)
	if err != nil {
		if isOutsideRoot(err) {
			return rdmaHardwareID{}, false, err
		}
		if !os.IsNotExist(err) {
			logger.V(2).Info("unreadable RDMA class_code attribute, ignoring for rule matching",
				"hca", hca, "error", err)
		}
		return id, true, nil
	}
	classVal, parseErr := parseHexUint64(classRaw)
	if parseErr != nil {
		logger.V(2).Info("invalid RDMA class_code attribute, ignoring for rule matching",
			"hca", hca, "raw", strings.TrimSpace(classRaw), "error", parseErr)
		return id, true, nil
	}
	id.classCode = classVal
	id.hasClassCode = true
	return id, true, nil
}

// parseRDMADriverConfig parses rdma_devices.conf rules, ignoring blank lines, comments,
// and malformed entries.
func parseRDMADriverConfig(logger klog.Logger, data []byte) []rdmaDriverRule {
	lines := strings.Split(string(data), "\n")
	rules := make([]rdmaDriverRule, 0, len(lines))
	for i, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 4 {
			logger.V(2).Info("skipping malformed rdma_devices.conf line", "line", i+1)
			continue
		}
		vendor, err := parseRDMAMatchField(fields[0])
		if err != nil {
			logger.V(2).Info("skipping rdma_devices.conf line with invalid vendor",
				"line", i+1, "vendor", fields[0], "error", err)
			continue
		}
		device, err := parseRDMAMatchField(fields[1])
		if err != nil {
			logger.V(2).Info("skipping rdma_devices.conf line with invalid device",
				"line", i+1, "device", fields[1], "error", err)
			continue
		}
		classCode, err := parseRDMAMatchField(fields[2])
		if err != nil {
			logger.V(2).Info("skipping rdma_devices.conf line with invalid class_code",
				"line", i+1, "classCode", fields[2], "error", err)
			continue
		}
		collection := fields[3]
		if !isValidRDMADriverCollection(collection) {
			logger.V(2).Info("skipping rdma_devices.conf line with invalid collection name",
				"line", i+1, "collection", collection)
			continue
		}
		rules = append(rules, rdmaDriverRule{
			triple: rdmaMatchTriple{
				vendor:    vendor,
				device:    device,
				classCode: classCode,
			},
			collection: collection,
		})
	}
	return rules
}

// selectRDMADriverCollections selects all deduplicated collections for the most specific
// matching triple in rules, breaking ties between distinct triples by table order.
func selectRDMADriverCollections(rules []rdmaDriverRule, id rdmaHardwareID) ([]string, bool) {
	bestSpecificity := -1
	var bestTriple rdmaMatchTriple
	for _, rule := range rules {
		if !rule.triple.matches(id) {
			continue
		}
		spec := rule.triple.specificity()
		if spec > bestSpecificity {
			bestSpecificity = spec
			bestTriple = rule.triple
		}
	}
	if bestSpecificity < 0 {
		return nil, false
	}

	cols := make([]string, 0, 2)
	seen := make(map[string]struct{}, 2)
	for _, rule := range rules {
		if rule.triple != bestTriple {
			continue
		}
		if _, dup := seen[rule.collection]; dup {
			continue
		}
		seen[rule.collection] = struct{}{}
		cols = append(cols, rule.collection)
	}
	return cols, true
}

func loadRDMADriverConfig(logger klog.Logger, hfs *hostfs.ReadOnlyHostFS) *rdmaDriverConfig {
	for _, dir := range rdmaDriverConfigDirs {
		confPath := path.Join(dir, rdmaDriverConfFile)
		data, err := hfs.ReadRegularFile(confPath, rdmaDriverConfigMaxBytes)
		switch {
		case err == nil:
			return &rdmaDriverConfig{
				dir:   dir,
				rules: parseRDMADriverConfig(logger, data),
			}
		case errors.Is(err, fs.ErrNotExist):
			continue
		default:
			logger.V(2).Info("skipping unreadable host RDMA driver config",
				"path", confPath, "error", err)
		}
	}
	return nil
}

func readRDMADriverCollectionPaths(
	logger klog.Logger,
	hfs *hostfs.ReadOnlyHostFS,
	configDir, collection string,
) []string {
	listPath := path.Join(configDir, collection+".list")
	data, err := hfs.ReadRegularFile(listPath, rdmaDriverConfigMaxBytes)
	if err != nil {
		logger.V(2).Info("skipping unreadable host RDMA driver collection list",
			"path", listPath, "error", err)
		return nil
	}
	lines := strings.Split(string(data), "\n")
	paths := make([]string, 0, len(lines))
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		paths = append(paths, line)
	}
	return paths
}

// validateRDMADriverTargetPath enforces that a host driver target path is absolute, canonical,
// free of wildcards and parent traversal, and inside an allowed driver directory prefix.
func validateRDMADriverTargetPath(p string) error {
	if p == "" {
		return errors.New("empty path")
	}
	if !strings.HasPrefix(p, "/") {
		return fmt.Errorf("path %q is not absolute", p)
	}
	if strings.ContainsRune(p, '\x00') {
		return fmt.Errorf("path %q contains NUL byte", p)
	}
	if strings.ContainsAny(p, "*?[") {
		return fmt.Errorf("path %q contains wildcard characters", p)
	}
	if filepath.Clean(p) != p {
		return fmt.Errorf("path %q is not canonical", p)
	}
	for _, prefix := range rdmaDriverAllowedPrefixes {
		if strings.HasPrefix(p, prefix) {
			return nil
		}
	}
	return fmt.Errorf("path %q is outside allowed RDMA driver prefixes", p)
}

// appendRDMADriverMounts inspects granted HCAs and appends deduplicated read-only mounts
// for verified host user-space verbs driver files without failing allocation on missing files.
func appendRDMADriverMounts(
	logger klog.Logger,
	hfs *hostfs.ReadOnlyHostFS,
	sysfsRoot string,
	grants []string,
	resp *ContainerAllocateResponse,
) {
	if resp == nil || len(grants) == 0 {
		return
	}
	if hfs == nil {
		logger.V(4).Info("host root filesystem unavailable, skipping host RDMA driver mounts")
		return
	}

	realSysfsRoot, err := filepath.EvalSymlinks(sysfsRoot)
	if err != nil {
		logger.V(2).Info("unable to resolve sysfs root for RDMA driver mounts",
			"sysfsRoot", sysfsRoot, "error", err)
		return
	}

	existingMounts := make(map[string]struct{}, len(resp.Mounts))
	for _, m := range resp.Mounts {
		if m == nil {
			continue
		}
		if m.ContainerPath != "" {
			existingMounts[filepath.Clean(m.ContainerPath)] = struct{}{}
		}
		if m.HostPath != "" {
			existingMounts[filepath.Clean(m.HostPath)] = struct{}{}
		}
	}

	var (
		hostCfg         *rdmaDriverConfig
		hostCfgLoaded   bool
		collectionCache map[string][]string
		checkedPaths    = make(map[string]struct{})
	)

	for _, hca := range grants {
		hwID, ok, err := readRDMAHardwareID(logger, realSysfsRoot, hca)
		if err != nil {
			logger.V(2).Info("skipping RDMA driver inspection for HCA",
				"hca", hca, "error", err)
			continue
		}
		if !ok {
			continue
		}

		if !hostCfgLoaded {
			hostCfg = loadRDMADriverConfig(logger, hfs)
			hostCfgLoaded = true
		}

		var candidates []string
		matchedHostRule := false
		if hostCfg != nil {
			if cols, matched := selectRDMADriverCollections(hostCfg.rules, hwID); matched {
				matchedHostRule = true
				if collectionCache == nil {
					collectionCache = make(map[string][]string, len(cols))
				}
				for _, col := range cols {
					paths, cached := collectionCache[col]
					if !cached {
						paths = readRDMADriverCollectionPaths(logger, hfs, hostCfg.dir, col)
						collectionCache[col] = paths
					}
					candidates = append(candidates, paths...)
				}
			}
		}

		if !matchedHostRule && hwID.vendor == huaweiUBRDMAVendorID && hwID.device == huaweiUBRDMADeviceID {
			candidates = builtinHuaweiUBRDMADriverPaths
		}

		for _, target := range candidates {
			if _, seen := checkedPaths[target]; seen {
				continue
			}
			checkedPaths[target] = struct{}{}

			if _, exists := existingMounts[target]; exists {
				continue
			}
			if err := validateRDMADriverTargetPath(target); err != nil {
				logger.V(2).Info("skipping invalid host RDMA driver target path",
					"hca", hca, "path", target, "error", err)
				continue
			}
			resolvedTarget, info, err := hfs.StatResolved(target)
			switch {
			case errors.Is(err, fs.ErrNotExist):
				logger.V(4).Info("skipping absent host RDMA driver file",
					"hca", hca, "path", target)
				continue
			case err != nil:
				logger.V(2).Info("skipping unverifiable host RDMA driver path",
					"hca", hca, "path", target, "error", err)
				continue
			case !info.Mode().IsRegular():
				logger.V(2).Info("skipping non-regular host RDMA driver path",
					"hca", hca, "path", target, "mode", info.Mode().Type().String())
				continue
			}
			if err := validateRDMADriverTargetPath(resolvedTarget); err != nil {
				logger.V(2).Info("skipping host RDMA driver symlink resolving to disallowed path",
					"hca", hca, "path", target, "resolved", resolvedTarget, "error", err)
				continue
			}

			existingMounts[target] = struct{}{}
			resp.Mounts = append(resp.Mounts, &Mount{
				HostPath:      target,
				ContainerPath: target,
				ReadOnly:      true,
			})
		}
	}
}
