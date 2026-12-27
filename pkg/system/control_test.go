package system

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/util/sets"
)

func TestConfigureControl(t *testing.T) {
	ConfigureControl(
		"secret",
		true,
		[]string{"csi-driver-nfs"},
		[]string{"model-transfer"},
		true,
		true,
	)

	assert.Equal(t, "secret", BootstrapPassword.Get())
	assert.True(t, DisableAuths.Get())
	assert.Equal(t, sets.New("csi-driver-nfs"), DisableApplications.Get())
	assert.Equal(t, sets.New("model-transfer"), EnableApplications.Get())
	assert.True(t, DisableAcceleratorAllocator.Get())
	assert.True(t, DisableRDMAAllocator.Get())
}
