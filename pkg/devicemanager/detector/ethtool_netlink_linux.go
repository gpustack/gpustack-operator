//go:build linux

package detector

import (
	"errors"
	"net"
	"os"
	"runtime"
	"sync"

	"golang.org/x/sys/unix"
)

const (
	ethtoolSocketTimeoutSec = 2
	ethtoolRecvBufBytes     = 64 << 10
	ethtoolMaxRecvPackets   = 64
	ethtoolMaxReplyBytes    = 1 << 20

	procThreadSelfNetNSPath = "/proc/thread-self/ns/net"
	procSelfNetNSPath       = "/proc/self/ns/net"
	procHostNetNSPath       = "/proc/1/ns/net"
)

var ethtoolSetnsMu sync.Mutex

// queryEthtoolLinkStats fetches read-only Ethernet PHY and FEC counters from Linux Generic
// Netlink ethtool for the requested host Ethernet netdevs. When running outside the host network
// namespace, it batches one locked-thread setns into /proc/1/ns/net and verifies each netdev's
// ifindex before querying.
func queryEthtoolLinkStats(_ string, targets []ethtoolQueryTarget) map[string]ethtoolLinkStats {
	return executeEthtoolQuery(targets, linuxEthtoolNetnsOps())
}

func linuxEthtoolNetnsOps() ethtoolNetnsOps {
	return ethtoolNetnsOps{
		checkNetns:     checkLinuxHostNetns,
		runInHostNetns: runInLinuxHostNetns,
		lookupIfindex:  lookupLinuxIfindex,
		querySocket:    queryLinuxEthtoolSocket,
	}
}

func statThreadNetNS() (os.FileInfo, error) {
	info, err := os.Stat(procThreadSelfNetNSPath)
	if err != nil && errors.Is(err, os.ErrNotExist) {
		return os.Stat(procSelfNetNSPath)
	}
	return info, err
}

func openThreadNetNS() (int, error) {
	fd, err := unix.Open(procThreadSelfNetNSPath, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil && errors.Is(err, unix.ENOENT) {
		return unix.Open(procSelfNetNSPath, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	}
	return fd, err
}

func checkLinuxHostNetns() (ethtoolNetnsMode, error) {
	selfInfo, err := statThreadNetNS()
	if err != nil {
		return ethtoolNetnsUnavailable, err
	}
	hostInfo, err := os.Stat(procHostNetNSPath)
	if err != nil {
		return ethtoolNetnsUnavailable, err
	}
	if os.SameFile(selfInfo, hostInfo) {
		return ethtoolNetnsSame, nil
	}
	return ethtoolNetnsDifferent, nil
}

func runInLinuxHostNetns(fn func() map[string]ethtoolLinkStats) (map[string]ethtoolLinkStats, error) {
	ethtoolSetnsMu.Lock()
	defer ethtoolSetnsMu.Unlock()

	type result struct {
		stats map[string]ethtoolLinkStats
		err   error
	}
	done := make(chan result, 1)

	go func() {
		runtime.LockOSThread()

		// Open the current thread's network namespace after locking the OS thread so origFD
		// always matches this OS thread's namespace.
		origFD, err := openThreadNetNS()
		if err != nil {
			runtime.UnlockOSThread()
			done <- result{err: err}
			return
		}
		hostFD, err := unix.Open(procHostNetNSPath, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			_ = unix.Close(origFD)
			runtime.UnlockOSThread()
			done <- result{err: err}
			return
		}
		if err := unix.Setns(hostFD, unix.CLONE_NEWNET); err != nil {
			_ = unix.Close(hostFD)
			_ = unix.Close(origFD)
			runtime.UnlockOSThread()
			done <- result{err: err}
			return
		}
		_ = unix.Close(hostFD)

		stats := fn()

		restoreErr := unix.Setns(origFD, unix.CLONE_NEWNET)
		_ = unix.Close(origFD)
		if restoreErr != nil {
			// Do not unlock the OS thread when restoring the original netns fails: leaving it
			// locked causes the Go runtime to terminate this thread instead of returning a
			// host-netns thread to the goroutine pool.
			logger.Error(restoreErr, "Failed to restore original network namespace after ethtool query; terminating OS thread")
			done <- result{stats: stats}
			return
		}
		runtime.UnlockOSThread()
		done <- result{stats: stats}
	}()

	res := <-done
	return res.stats, res.err
}

func lookupLinuxIfindex(netdev string) (int, error) {
	iface, err := net.InterfaceByName(netdev)
	if err != nil {
		return 0, err
	}
	return iface.Index, nil
}

func queryLinuxEthtoolSocket(targets []ethtoolQueryTarget) map[string]ethtoolLinkStats {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_GENERIC)
	if err != nil {
		logger.V(2).Info("Skipping Generic Netlink ethtool query: failed to open socket", "err", err)
		return nil
	}
	defer func() { _ = unix.Close(fd) }()

	tv := unix.Timeval{Sec: ethtoolSocketTimeoutSec}
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
		logger.V(2).Info("Skipping Generic Netlink ethtool query: failed to set SO_RCVTIMEO", "err", err)
		return nil
	}
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_SNDTIMEO, &tv); err != nil {
		logger.V(2).Info("Skipping Generic Netlink ethtool query: failed to set SO_SNDTIMEO", "err", err)
		return nil
	}
	if err := unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		logger.V(2).Info("Skipping Generic Netlink ethtool query: failed to bind socket", "err", err)
		return nil
	}

	var seq uint32 = 1
	familyReq := buildGenlGetFamilyRequest(seq, ethtoolGenlName)
	familyResp, err := linuxNetlinkRoundTrip(fd, familyReq, seq)
	if err != nil {
		logger.V(2).Info("Skipping Generic Netlink ethtool query: family lookup round-trip failed", "err", err)
		return nil
	}
	familyID, err := parseGenlFamilyID(familyResp, seq)
	if err != nil || familyID == 0 {
		logger.V(2).Info("Skipping Generic Netlink ethtool query: ethtool family unavailable", "err", err, "familyID", familyID)
		return nil
	}

	out := make(map[string]ethtoolLinkStats, len(targets))
	for _, target := range targets {
		var stats ethtoolLinkStats

		seq++
		fecReq := buildEthtoolFECGetRequest(familyID, seq, target.netdev, uint32(target.ifindex))
		if fecResp, rerr := linuxNetlinkRoundTrip(fd, fecReq, seq); rerr != nil {
			logger.V(2).Info("Generic Netlink ethtool FEC round-trip failed", "netdev", target.netdev, "err", rerr)
		} else if perr := parseEthtoolFECReply(fecResp, seq, &stats); perr != nil {
			logger.V(2).Info("Generic Netlink ethtool FEC reply parse failed", "netdev", target.netdev, "err", perr)
		}

		seq++
		statsReq := buildEthtoolStatsGetRequest(familyID, seq, target.netdev, uint32(target.ifindex))
		if statsResp, rerr := linuxNetlinkRoundTrip(fd, statsReq, seq); rerr != nil {
			logger.V(2).Info("Generic Netlink ethtool ETH_PHY stats round-trip failed", "netdev", target.netdev, "err", rerr)
		} else if perr := parseEthtoolStatsReply(statsResp, seq, &stats); perr != nil {
			logger.V(2).Info("Generic Netlink ethtool ETH_PHY stats reply parse failed", "netdev", target.netdev, "err", perr)
		}

		if stats.hasAny() {
			out[target.netdev] = stats
		}
	}
	return out
}

func linuxNetlinkRoundTrip(fd int, req []byte, seq uint32) ([]byte, error) {
	kernelAddr := &unix.SockaddrNetlink{Family: unix.AF_NETLINK}
	for {
		err := unix.Sendto(fd, req, 0, kernelAddr)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return nil, err
		}
		break
	}

	buf := make([]byte, ethtoolRecvBufBytes)
	var assembled []byte
	for i := 0; i < ethtoolMaxRecvPackets; i++ {
		n, from, err := unix.Recvfrom(fd, buf, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if sa, ok := from.(*unix.SockaddrNetlink); ok && sa.Pid != 0 {
			continue
		}
		if n < nlmsgHdrLen {
			return nil, errors.New("short netlink reply")
		}
		alignedAssembled := nlAlign(len(assembled))
		if alignedAssembled+n > ethtoolMaxReplyBytes {
			return nil, errors.New("netlink reply exceeds maximum size")
		}
		chunk := buf[:n]
		msgs, err := parseNetlinkMessages(chunk)
		if err != nil {
			return nil, err
		}

		matched := false
		done := false
		for _, msg := range msgs {
			if msg.seq != seq {
				continue
			}
			matched = true
			if msg.msgType == nlmsgDone || msg.msgType == nlmsgError {
				done = true
				break
			}
			if (msg.flags & nlmFMulti) == 0 {
				done = true
				break
			}
		}
		if matched {
			if pad := alignedAssembled - len(assembled); pad > 0 {
				assembled = append(assembled, make([]byte, pad)...)
			}
			assembled = append(assembled, chunk...)
		}
		if done {
			return assembled, nil
		}
	}
	return nil, errors.New("netlink reply did not complete within packet limit")
}
