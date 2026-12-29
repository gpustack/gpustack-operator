// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

//go:build !linux || !cgo

package enflame

import (
	"errors"

	klog "k8s.io/klog/v2"
)

func defaultVirtDrsProbe(_ klog.Logger) func() virtDrsSnapshot {
	return func() virtDrsSnapshot {
		return virtDrsSnapshot{
			initErr: errors.New("EFML virtualization/DRS probe requires linux with CGO"),
		}
	}
}
