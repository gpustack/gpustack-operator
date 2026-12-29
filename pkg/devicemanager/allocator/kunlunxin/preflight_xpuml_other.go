// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

//go:build !linux || !cgo

package kunlunxin

import (
	"errors"

	klog "k8s.io/klog/v2"
)

func defaultXPUMLProbe(_ klog.Logger) func() xpumlSnapshot {
	return func() xpumlSnapshot {
		return xpumlSnapshot{
			initErr: errors.New("XPUML preflight probe requires linux with CGO"),
		}
	}
}
