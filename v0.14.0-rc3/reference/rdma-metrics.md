# RDMA Metrics

Evidence: contract. The Device Manager exports 15 `gpustack_rdma_*` Prometheus metric families on `/metrics`
(HTTPS port `32443` by default) from an atomic in-memory snapshot with zero scrape-time I/O. The dashboards,
scrape configuration, and alerting rules live on [Observability](../docs/operate/observability/index.md). Source:
`pkg/devicemanager/exporter/rdma_collector.go` — a family change there is a re-read, not an edit from memory.

## Contents

- [Port info and state](#port-info-and-state)
- [Cumulative port counters](#cumulative-port-counters)
- [Exporter selection](#exporter-selection)

## Port info and state

| Metric | Type | Labels | Semantics |
|---|---|---|---|
| `gpustack_rdma_port_info` | Gauge (`1`) | `node`, `adapter`, `port`, `link_layer`, `netdev`, `pci_bdf`, `rate_gbps` | Physical PCIe and *UB* Host *RoCE* port metadata |
| `gpustack_rdma_port_state` | Gauge (`0..5`) | `node`, `adapter`, `port`, `link_layer` | `0=UNKNOWN`, `1=DOWN`, `2=INIT`, `3=ARMED`, `4=ACTIVE`, `5=ACTIVE_DEFER` |

Mutable attributes (`netdev`, `pci_bdf`, `rate_gbps`) stay isolated on `gpustack_rdma_port_info` so
link-rate changes or interface moves never split counter series.

## Cumulative port counters

All 13 cumulative `gpustack_rdma_<counter>_total` counters share the immutable 4-label key (`node`,
`adapter`, `port`, `link_layer`). Unsupported, unreadable, or `UINT64_MAX` counters are omitted
rather than emitted as `0`, and *forward error correction (FEC)* bit and block counters stay separate:

| Metric | Source priority | Unit / Scope |
|---|---|---|
| `gpustack_rdma_link_down_total` | `hw_counters/link_downed`, Ethernet `carrier_down_count`, `counters/link_downed` | Link-down transitions |
| `gpustack_rdma_pcs_symbol_errors_total` | Generic Netlink `ethtool` `ETH_PHY`, `hw_counters`, `counters/symbol_error` | Physical-layer symbol errors |
| `gpustack_rdma_fec_corrected_bits_total` | Generic Netlink `ethtool` `CORR_BITS`, `hw_counters` | Corrected *FEC* bits |
| `gpustack_rdma_fec_corrected_blocks_total` | Generic Netlink `ethtool` `CORRECTED`, `hw_counters` | Corrected *FEC* blocks |
| `gpustack_rdma_fec_uncorrectable_blocks_total` | Generic Netlink `ethtool` `UNCORR`, `hw_counters` | Uncorrectable *FEC* blocks |
| `gpustack_rdma_port_rcv_errors_total` | `hw_counters/port_rcv_errors`, `counters/port_rcv_errors` | Port receive errors |
| `gpustack_rdma_port_xmit_discards_total` | `hw_counters/port_xmit_discards`, `counters/port_xmit_discards` | Port transmit discards |
| `gpustack_rdma_excessive_buffer_overrun_errors_total` | `hw_counters/excessive_buffer_overrun_errors`, `counters/...` | Buffer overrun errors |
| `gpustack_rdma_np_cnp_sent_total` | `hw_counters/np_cnp_sent` | *RoCE* notification CNPs sent |
| `gpustack_rdma_rp_cnp_handled_total` | `hw_counters/rp_cnp_handled` | *RoCE* reaction CNPs handled |
| `gpustack_rdma_out_of_buffer_total` | `hw_counters/out_of_buffer` | Out-of-buffer drops |
| `gpustack_rdma_rx_bytes_total` | `port_rcv_data` (`× 4` bytes), Ethernet `statistics/rx_bytes` | Received bytes |
| `gpustack_rdma_tx_bytes_total` | `port_xmit_data` (`× 4` bytes), Ethernet `statistics/tx_bytes` | Transmitted bytes |

## Exporter selection

On multi-vendor `Node`s, the Ready `device-manager` `Pod` whose `gpustack.ai/manufacturer` label sorts
first acts as the single node exporter so each physical port is emitted once.

---

**See also** — [Observability](../docs/operate/observability/index.md) (dashboards, scrape configuration, and alerting rules) · [Network Topology](rdma-network-topology.md) (interface inventory and link-state vocabulary) · [RDMA Operations](../docs/modules/rdma/operations/index.md) (endpoint requests and NUMA alignment)
