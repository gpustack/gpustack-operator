package peer

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"gpustack.ai/gpustack/pkg/modelmanager/store"
)

func TestValidateListingKindMatrix(t *testing.T) {
	cases := []struct {
		name    string
		got     string
		want    string
		refused bool
	}{
		{name: "a model pull accepts a legacy listing", got: "", want: store.MarkerKindModel},
		{name: "a model pull accepts a model listing", got: store.MarkerKindModel, want: store.MarkerKindModel},
		{name: "a model pull refuses a kernel listing", got: store.MarkerKindKernel, want: store.MarkerKindModel, refused: true},
		{name: "a model pull refuses a state listing", got: store.MarkerKindForgeState, want: store.MarkerKindModel, refused: true},

		{name: "a kernel pull accepts a kernel listing", got: store.MarkerKindKernel, want: store.MarkerKindKernel},
		{name: "a kernel pull refuses a legacy listing", got: "", want: store.MarkerKindKernel, refused: true},
		{name: "a kernel pull refuses a model listing", got: store.MarkerKindModel, want: store.MarkerKindKernel, refused: true},
		{name: "a kernel pull refuses a state listing", got: store.MarkerKindForgeState, want: store.MarkerKindKernel, refused: true},

		{name: "a state pull accepts a state listing", got: store.MarkerKindForgeState, want: store.MarkerKindForgeState},
		{name: "a state pull refuses a legacy listing", got: "", want: store.MarkerKindForgeState, refused: true},
		{name: "a state pull refuses a model listing", got: store.MarkerKindModel, want: store.MarkerKindForgeState, refused: true},
		{name: "a state pull refuses a kernel listing", got: store.MarkerKindKernel, want: store.MarkerKindForgeState, refused: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateListingKind(c.got, c.want)
			if c.refused {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "refused")
				return
			}
			assert.NoError(t, err)
		})
	}
}
