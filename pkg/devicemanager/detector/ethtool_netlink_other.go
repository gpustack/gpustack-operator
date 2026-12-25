//go:build !linux

package detector

// queryEthtoolLinkStats is a no-op stub off Linux where Generic Netlink is unavailable.
func queryEthtoolLinkStats(_ string, _ []ethtoolQueryTarget) map[string]ethtoolLinkStats {
	return nil
}
