package sshserver

import (
	"strings"
	"testing"
)

func TestParseCapabilities(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		input    string
		wantMask uint64
		wantErr  bool
	}{
		{
			name:     "empty string",
			input:    "",
			wantMask: 0,
		},
		{
			name:     "rdma capabilities without prefix",
			input:    "IPC_LOCK,SYS_RESOURCE",
			wantMask: (1 << CapIPCLock) | (1 << CapSysResource),
		},
		{
			name:     "case insensitive with CAP_ prefix and spaces",
			input:    " cap_ipc_lock , CAP_SYS_RESOURCE , ipc_lock ",
			wantMask: (1 << CapIPCLock) | (1 << CapSysResource),
		},
		{
			name:    "unknown capability rejected",
			input:   "IPC_LOCK,NOT_A_REAL_CAP",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseCapabilities(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseCapabilities(%q) expected error, got mask %#x", tc.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseCapabilities(%q) unexpected error: %v", tc.input, err)
			}
			if got != tc.wantMask {
				t.Fatalf("ParseCapabilities(%q) = %#x, want %#x", tc.input, got, tc.wantMask)
			}
		})
	}
}

func TestParseProcStatus(t *testing.T) {
	t.Parallel()

	sample := `Name:	gpustack-sshd
Uid:	0	0	0	0
Gid:	0	0	0	0
Groups:	0 10 20
CapInh:	0000000000000001
CapPrm:	00000000a80425fb
CapEff:	00000000a80425fb
CapBnd:	00000000a80425fb
CapAmb:	0000000000000000
`
	st, err := ParseProcStatus(strings.NewReader(sample))
	if err != nil {
		t.Fatalf("ParseProcStatus: %v", err)
	}
	if st.CapInh != 0x1 {
		t.Errorf("CapInh = %#x, want 0x1", st.CapInh)
	}
	if st.CapEff != 0xa80425fb {
		t.Errorf("CapEff = %#x, want 0xa80425fb", st.CapEff)
	}
	if st.CapBnd != 0xa80425fb {
		t.Errorf("CapBnd = %#x, want 0xa80425fb", st.CapBnd)
	}
	if len(st.Groups) != 3 || st.Groups[0] != 0 || st.Groups[1] != 10 || st.Groups[2] != 20 {
		t.Errorf("Groups = %v, want [0 10 20]", st.Groups)
	}
}

func TestComputeEffectiveKeepMask(t *testing.T) {
	t.Parallel()

	ipcAndSysRes := uint64((1 << CapIPCLock) | (1 << CapSysResource))
	onlyIPCLock := uint64(1 << CapIPCLock)

	if got := ComputeEffectiveKeepMask(0, 0xffffffff); got != 0 {
		t.Errorf("empty keep = %#x, want 0", got)
	}
	// Keeps only capabilities already in CapPrm so execve as root can never escalate.
	if got := ComputeEffectiveKeepMask(ipcAndSysRes, onlyIPCLock); got != onlyIPCLock {
		t.Errorf("masked keep = %#x, want %#x", got, onlyIPCLock)
	}
	if got := ComputeEffectiveKeepMask(ipcAndSysRes, ipcAndSysRes|(1<<CapSetpcap)); got != ipcAndSysRes {
		t.Errorf("rdma keep = %#x, want %#x", got, ipcAndSysRes)
	}
}

func TestPlanBoundingDrop(t *testing.T) {
	t.Parallel()

	rdmaMask := uint64((1 << CapIPCLock) | (1 << CapSysResource))
	defaultContainerCaps := uint64((1 << CapChown) | (1 << CapSetpcap) | (1 << CapMknod) | (1 << CapIPCLock) | (1 << CapSysResource))

	cases := []struct {
		name          string
		status        ProcStatus
		keepMask      uint64
		wantDropCount int
		wantKeepFinal uint64
		wantErr       bool
	}{
		{
			name: "standard container drops every bounding bit",
			status: ProcStatus{
				CapEff: defaultContainerCaps,
				CapPrm: defaultContainerCaps,
				CapBnd: defaultContainerCaps,
			},
			keepMask:      0,
			wantDropCount: 5,
			wantKeepFinal: 0,
		},
		{
			name: "rdma container keeps only IPC_LOCK and SYS_RESOURCE",
			status: ProcStatus{
				CapEff: defaultContainerCaps,
				CapPrm: defaultContainerCaps,
				CapBnd: defaultContainerCaps,
			},
			keepMask:      rdmaMask,
			wantDropCount: 3,
			wantKeepFinal: rdmaMask,
		},
		{
			name: "restricted PSA with CAP_SETPCAP absent and CapBnd already empty succeeds",
			status: ProcStatus{
				CapEff: 0,
				CapPrm: 0,
				CapBnd: 0,
			},
			keepMask:      0,
			wantDropCount: 0,
			wantKeepFinal: 0,
		},
		{
			name: "CAP_SETPCAP absent while non-kept CapBnd bits remain fails closed",
			status: ProcStatus{
				CapEff: 1 << CapMknod,
				CapPrm: 1 << CapMknod,
				CapBnd: 1 << CapMknod,
			},
			keepMask: 0,
			wantErr:  true,
		},
		{
			name: "CAP_SETPCAP absent with only kept bits remaining in CapBnd succeeds",
			status: ProcStatus{
				CapEff: rdmaMask,
				CapPrm: rdmaMask,
				CapBnd: rdmaMask,
			},
			keepMask:      rdmaMask,
			wantDropCount: 0,
			wantKeepFinal: rdmaMask,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			toDrop, effectiveKeep, err := PlanBoundingDrop(tc.status, tc.keepMask)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got toDrop=%v effectiveKeep=%#x", toDrop, effectiveKeep)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(toDrop) != tc.wantDropCount {
				t.Errorf("len(toDrop) = %d (%v), want %d", len(toDrop), toDrop, tc.wantDropCount)
			}
			if effectiveKeep != tc.wantKeepFinal {
				t.Errorf("effectiveKeep = %#x, want %#x", effectiveKeep, tc.wantKeepFinal)
			}
			// Verify applying drops leaves only effectiveKeep.
			remaining := tc.status.CapBnd
			for _, c := range toDrop {
				remaining &^= 1 << c
			}
			if remaining != tc.wantKeepFinal {
				t.Errorf("remaining CapBnd = %#x, want %#x", remaining, tc.wantKeepFinal)
			}
		})
	}
}

func TestShouldTolerateSetgroupsEPERM(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		status        ProcStatus
		procSetgroups string
		want          bool
	}{
		{
			name:          "CAP_SETGID absent with extra workload groups is tolerated",
			status:        ProcStatus{CapEff: 0, Groups: []int{0, 10, 44}},
			procSetgroups: "allow\n",
			want:          true,
		},
		{
			name:          "CAP_SETGID present with setgroups deny is tolerated",
			status:        ProcStatus{CapEff: 1 << CapSetgid, Groups: []int{0, 10}},
			procSetgroups: "deny\n",
			want:          true,
		},
		{
			name:          "CAP_SETGID present with setgroups allow fails closed",
			status:        ProcStatus{CapEff: 1 << CapSetgid, Groups: []int{0}},
			procSetgroups: "allow\n",
			want:          false,
		},
		{
			name:          "CAP_SETGID present with empty setgroups fails closed",
			status:        ProcStatus{CapEff: 1 << CapSetgid},
			procSetgroups: "",
			want:          false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := ShouldTolerateSetgroupsEPERM(tc.status, tc.procSetgroups); got != tc.want {
				t.Errorf("ShouldTolerateSetgroupsEPERM() = %v, want %v", got, tc.want)
			}
		})
	}
}
