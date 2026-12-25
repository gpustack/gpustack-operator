package exporter

import "context"

// pollRDMA runs one RDMA link-health sampling round using the shared Ready-Pod election.
// Non-elected Pods clear any prior snapshot and skip sysfs, netdev, and Generic Netlink reads.
func (p *Poller) pollRDMA(ctx context.Context) {
	p.pollRDMAWithElection(ctx, nil)
}

func (p *Poller) pollRDMAWithElection(ctx context.Context, election *electionResult) {
	if ctx.Err() != nil {
		return
	}
	if p.noInterfaceMetrics || p.rdmaReader == nil {
		p.rdmaSnapshot.Store(nil)
		return
	}

	var (
		elected bool
		err     error
	)
	if election != nil {
		elected, err = election.elected, election.err
	} else {
		elected, err = p.exporting(ctx)
	}
	if err != nil {
		p.logRDMARoleFailure(err)
		p.rdmaSnapshot.Store(nil)
		return
	}
	p.lastRDMARoleFailure = ""

	if !elected {
		p.rdmaSnapshot.Store(nil)
		return
	}

	snap, err := p.rdmaReader()
	if err != nil {
		p.logRDMAFailure(err)
		p.rdmaSnapshot.Store(nil)
		return
	}

	p.lastRDMAFailure = ""
	if ctx.Err() != nil {
		return
	}
	p.rdmaSnapshot.Store(&snap)
}

func (p *Poller) logRDMAFailure(err error) {
	if reason := err.Error(); reason != p.lastRDMAFailure {
		p.lastRDMAFailure = reason
		logger.Error(err, "polling RDMA port health metrics", "node", p.nodeName)
		return
	}
	logger.V(2).Info("polling RDMA port health metrics still failing",
		"node", p.nodeName, "reason", p.lastRDMAFailure)
}

func (p *Poller) logRDMARoleFailure(err error) {
	if reason := err.Error(); reason != p.lastRDMARoleFailure {
		p.lastRDMARoleFailure = reason
		logger.Error(err, "deciding whether to export RDMA metrics, skipping RDMA sampling",
			"node", p.nodeName)
		return
	}
	logger.V(2).Info("still cannot decide whether to export RDMA metrics",
		"node", p.nodeName, "reason", p.lastRDMARoleFailure)
}
