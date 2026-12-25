package exporter

import (
	"strconv"

	"github.com/prometheus/client_golang/prometheus"
)

// _RDMANamespace prefixes every RDMA link-health family this collector publishes.
const _RDMANamespace = "gpustack_rdma_"

// NewRDMACollector returns the Prometheus collector publishing physical Linux RDMA port metadata,
// operational state, and the 13 canonical link-health and throughput counters from the poller's
// atomic in-memory snapshot with zero scrape-time I/O.
func NewRDMACollector(poller *Poller) prometheus.Collector {
	portInfoLabels := []string{
		"node", "adapter", "port", "link_layer", "netdev", "pci_bdf", "rate_gbps",
	}
	portMetricLabels := []string{
		"node", "adapter", "port", "link_layer",
	}

	return &rdmaCollector{
		poller: poller,

		portInfo: prometheus.NewDesc(
			_RDMANamespace+"port_info",
			"Static and operational metadata of a physical RDMA port.",
			portInfoLabels, nil,
		),
		portState: prometheus.NewDesc(
			_RDMANamespace+"port_state",
			"Operational state of a physical RDMA port "+
				"(0=UNKNOWN, 1=DOWN, 2=INIT, 3=ARMED, 4=ACTIVE, 5=ACTIVE_DEFER).",
			portMetricLabels, nil,
		),
		linkDown: prometheus.NewDesc(
			_RDMANamespace+"link_down_total",
			"Cumulative physical link-down transitions on the RDMA port.",
			portMetricLabels, nil,
		),
		pcsSymbolErrors: prometheus.NewDesc(
			_RDMANamespace+"pcs_symbol_errors_total",
			"Cumulative PCS/PHY symbol errors on the RDMA port.",
			portMetricLabels, nil,
		),
		fecCorrectedBits: prometheus.NewDesc(
			_RDMANamespace+"fec_corrected_bits_total",
			"Cumulative FEC corrected bits on the RDMA port.",
			portMetricLabels, nil,
		),
		fecCorrectedBlocks: prometheus.NewDesc(
			_RDMANamespace+"fec_corrected_blocks_total",
			"Cumulative FEC corrected blocks on the RDMA port.",
			portMetricLabels, nil,
		),
		fecUncorrectableBlocks: prometheus.NewDesc(
			_RDMANamespace+"fec_uncorrectable_blocks_total",
			"Cumulative uncorrectable FEC blocks on the RDMA port.",
			portMetricLabels, nil,
		),
		portRcvErrors: prometheus.NewDesc(
			_RDMANamespace+"port_rcv_errors_total",
			"Cumulative RDMA port receive errors.",
			portMetricLabels, nil,
		),
		portXmitDiscards: prometheus.NewDesc(
			_RDMANamespace+"port_xmit_discards_total",
			"Cumulative RDMA port transmit discards.",
			portMetricLabels, nil,
		),
		excessiveBufferOverrunErrors: prometheus.NewDesc(
			_RDMANamespace+"excessive_buffer_overrun_errors_total",
			"Cumulative RDMA excessive buffer overrun errors.",
			portMetricLabels, nil,
		),
		npCNPSent: prometheus.NewDesc(
			_RDMANamespace+"np_cnp_sent_total",
			"Cumulative RoCE notification point CNPs sent on the RDMA port.",
			portMetricLabels, nil,
		),
		rpCNPHandled: prometheus.NewDesc(
			_RDMANamespace+"rp_cnp_handled_total",
			"Cumulative RoCE reaction point CNPs handled on the RDMA port.",
			portMetricLabels, nil,
		),
		outOfBuffer: prometheus.NewDesc(
			_RDMANamespace+"out_of_buffer_total",
			"Cumulative RDMA out-of-buffer drops on the RDMA port.",
			portMetricLabels, nil,
		),
		rxBytes: prometheus.NewDesc(
			_RDMANamespace+"rx_bytes_total",
			"Cumulative received bytes on the RDMA port.",
			portMetricLabels, nil,
		),
		txBytes: prometheus.NewDesc(
			_RDMANamespace+"tx_bytes_total",
			"Cumulative transmitted bytes on the RDMA port.",
			portMetricLabels, nil,
		),
	}
}

type rdmaCollector struct {
	poller *Poller

	portInfo                     *prometheus.Desc
	portState                    *prometheus.Desc
	linkDown                     *prometheus.Desc
	pcsSymbolErrors              *prometheus.Desc
	fecCorrectedBits             *prometheus.Desc
	fecCorrectedBlocks           *prometheus.Desc
	fecUncorrectableBlocks       *prometheus.Desc
	portRcvErrors                *prometheus.Desc
	portXmitDiscards             *prometheus.Desc
	excessiveBufferOverrunErrors *prometheus.Desc
	npCNPSent                    *prometheus.Desc
	rpCNPHandled                 *prometheus.Desc
	outOfBuffer                  *prometheus.Desc
	rxBytes                      *prometheus.Desc
	txBytes                      *prometheus.Desc
}

func (c *rdmaCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.portInfo
	ch <- c.portState
	ch <- c.linkDown
	ch <- c.pcsSymbolErrors
	ch <- c.fecCorrectedBits
	ch <- c.fecCorrectedBlocks
	ch <- c.fecUncorrectableBlocks
	ch <- c.portRcvErrors
	ch <- c.portXmitDiscards
	ch <- c.excessiveBufferOverrunErrors
	ch <- c.npCNPSent
	ch <- c.rpCNPHandled
	ch <- c.outOfBuffer
	ch <- c.rxBytes
	ch <- c.txBytes
}

type rdmaPortKey struct {
	adapter string
	port    uint32
}

func (c *rdmaCollector) Collect(ch chan<- prometheus.Metric) {
	if c.poller == nil {
		return
	}
	snap := c.poller.RDMASnapshot()
	if snap == nil || (len(snap.Ports) == 0 && len(snap.Counters) == 0) {
		return
	}

	nodeName := c.poller.NodeName()

	seenPorts := make(map[rdmaPortKey]struct{}, len(snap.Ports))
	for i := range snap.Ports {
		p := &snap.Ports[i]
		if p.Adapter == "" || p.Port == 0 {
			continue
		}
		key := rdmaPortKey{adapter: p.Adapter, port: p.Port}
		if _, dup := seenPorts[key]; dup {
			continue
		}
		seenPorts[key] = struct{}{}

		portStr := strconv.FormatUint(uint64(p.Port), 10)
		rateStr := ""
		if p.RateGbps != nil {
			rateStr = strconv.FormatFloat(*p.RateGbps, 'f', -1, 64)
		}

		ch <- gauge(c.portInfo, 1,
			nodeName, p.Adapter, portStr, p.LinkLayer, p.Netdev, p.PCIBDF, rateStr)
		ch <- gauge(c.portState, float64(p.StateCode),
			nodeName, p.Adapter, portStr, p.LinkLayer)
	}

	seenCounters := make(map[rdmaPortKey]struct{}, len(snap.Counters))
	for i := range snap.Counters {
		ct := &snap.Counters[i]
		if ct.Adapter == "" || ct.Port == 0 {
			continue
		}
		key := rdmaPortKey{adapter: ct.Adapter, port: ct.Port}
		if _, dup := seenCounters[key]; dup {
			continue
		}
		seenCounters[key] = struct{}{}

		portStr := strconv.FormatUint(uint64(ct.Port), 10)
		labels := []string{nodeName, ct.Adapter, portStr, ct.LinkLayer}

		emitCounterIfPresent(ch, c.linkDown, ct.LinkDown, labels)
		emitCounterIfPresent(ch, c.pcsSymbolErrors, ct.PCSSymbolErrors, labels)
		emitCounterIfPresent(ch, c.fecCorrectedBits, ct.FECCorrectedBits, labels)
		emitCounterIfPresent(ch, c.fecCorrectedBlocks, ct.FECCorrectedBlocks, labels)
		emitCounterIfPresent(ch, c.fecUncorrectableBlocks, ct.FECUncorrectableBlocks, labels)
		emitCounterIfPresent(ch, c.portRcvErrors, ct.PortRcvErrors, labels)
		emitCounterIfPresent(ch, c.portXmitDiscards, ct.PortXmitDiscards, labels)
		emitCounterIfPresent(ch, c.excessiveBufferOverrunErrors, ct.ExcessiveBufferOverrunErrors, labels)
		emitCounterIfPresent(ch, c.npCNPSent, ct.NPCNPSent, labels)
		emitCounterIfPresent(ch, c.rpCNPHandled, ct.RPCNPHandled, labels)
		emitCounterIfPresent(ch, c.outOfBuffer, ct.OutOfBuffer, labels)
		emitCounterIfPresent(ch, c.rxBytes, ct.RxBytes, labels)
		emitCounterIfPresent(ch, c.txBytes, ct.TxBytes, labels)
	}
}

func emitCounterIfPresent(ch chan<- prometheus.Metric, desc *prometheus.Desc, v *uint64, labels []string) {
	if v == nil {
		return
	}
	ch <- prometheus.MustNewConstMetric(desc, prometheus.CounterValue, float64(*v), labels...)
}
