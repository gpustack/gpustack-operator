package device

import (
	"fmt"
	"strconv"
	"strings"
)

// NormalizePCIBDF validates and normalizes a PCI Bus-Device-Function string into canonical
// lowercase "dddd:bb:dd.f" form (preserving >4 domain hex digits for 32-bit domains above 0xffff).
//
// It accepts 1-8 hex-digit domains, omitted domains (defaulting to 0000), omitted functions
// (defaulting to 0), and mixed case, while rejecting syntactically invalid strings or out-of-range
// bus (>0xff), device (>0x1f), or function (>0x7) values.
func NormalizePCIBDF(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}

	parts := strings.Split(s, ":")
	var domainStr, busStr, devFuncStr string
	switch len(parts) {
	case 2:
		domainStr = "0"
		busStr = parts[0]
		devFuncStr = parts[1]
	case 3:
		domainStr = parts[0]
		busStr = parts[1]
		devFuncStr = parts[2]
	default:
		return "", false
	}

	domain, ok := parseHexSegment(domainStr, 8, 0xffffffff)
	if !ok {
		return "", false
	}
	bus, ok := parseHexSegment(busStr, 2, 0xff)
	if !ok {
		return "", false
	}

	var devStr, funcStr string
	if before, after, hasDot := strings.Cut(devFuncStr, "."); hasDot {
		if strings.Contains(after, ".") {
			return "", false
		}
		devStr = before
		funcStr = after
	} else {
		devStr = devFuncStr
		funcStr = "0"
	}

	dev, ok := parseHexSegment(devStr, 2, 0x1f)
	if !ok {
		return "", false
	}
	fn, ok := parseHexSegment(funcStr, 1, 0x7)
	if !ok {
		return "", false
	}

	return fmt.Sprintf("%04x:%02x:%02x.%x", domain, bus, dev, fn), true
}

func parseHexSegment(s string, maxLen int, maxVal uint64) (uint64, bool) {
	if len(s) == 0 || len(s) > maxLen {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if !isASCIIHexDigit(s[i]) {
			return 0, false
		}
	}
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil || v > maxVal {
		return 0, false
	}
	return v, true
}

func isASCIIHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}
