package device

import "testing"

func TestDistanceToTopologyTier(t *testing.T) {
	cases := []struct {
		name     string
		distance TopologyDistance
		want     TopologyTier
	}{
		{name: "self", distance: TopologyDistanceSelf, want: TopologyTierSelf},
		{name: "link", distance: TopologyDistanceLink, want: TopologyTierFast},
		{name: "pix", distance: TopologyDistancePIX, want: TopologyTierSwitch},
		{name: "pxb", distance: TopologyDistancePXB, want: TopologyTierSwitch},
		{name: "phb", distance: TopologyDistancePHB, want: TopologyTierHost},
		{name: "node", distance: TopologyDistanceNode, want: TopologyTierCrossCPU},
		{name: "sys", distance: TopologyDistanceSys, want: TopologyTierCrossCPU},
		{name: "unknown", distance: TopologyDistanceUnknown, want: TopologyTierUnknown},
		{name: "negative out of range", distance: TopologyDistance(-1), want: TopologyTierUnknown},
		{name: "between levels", distance: TopologyDistance(15), want: TopologyTierUnknown},
		{name: "above unknown", distance: TopologyDistance(101), want: TopologyTierUnknown},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DistanceToTopologyTier(tc.distance); got != tc.want {
				t.Errorf("DistanceToTopologyTier(%d) = %q, want %q", tc.distance, got, tc.want)
			}
		})
	}
}
