package registryexport

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveRepository(t *testing.T) {
	v := Values{Namespace: "team-a", Forger: "qwen-decode-forger", Role: "decode", Generation: 3}

	cases := []struct {
		name   string
		prefix string
		want   string
	}{
		{name: "every placeholder resolves", prefix: "gpustack/{namespace}/{forger}/{role}/{generation}", want: "gpustack/team-a/qwen-decode-forger/decode/3"},
		{name: "a plain prefix is its own repository", prefix: "gpustack/forge", want: "gpustack/forge"},
		{name: "a placeholder may appear twice", prefix: "{forger}/{role}/{role}-{generation}", want: "qwen-decode-forger/decode/decode-3"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := ResolveRepository(c.prefix, v)
			require.NoError(t, err)
			assert.Equal(t, c.want, got)
		})
	}

	refused := map[string]string{
		"an unknown placeholder":               "gpustack/{tenant}",
		"a lone brace":                         "gpustack/team-{namespace",
		"an uppercase repository":              "GPStack/{namespace}",
		"a doubled slash":                      "gpustack//{role}",
		"an empty prefix":                      "",
		"a role that is not a repository word": "gpustack/{role}",
	}
	for name, prefix := range refused {
		t.Run(name, func(t *testing.T) {
			if name == "a role that is not a repository word" {
				v.Role = "Decode_Role"
			} else {
				v.Role = "decode"
			}
			_, err := ResolveRepository(prefix, v)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "team-a", "the refusal repeats no tenant")
		})
	}
}

func TestRegistryHost(t *testing.T) {
	cases := []struct {
		endpoint string
		want     string
		wantErr  bool
	}{
		{endpoint: "https://registry.example", want: "registry.example"},
		{endpoint: "https://registry.example/", want: "registry.example"},
		{endpoint: "https://registry.example:8443", want: "registry.example:8443"},
		{endpoint: "http://registry.example", wantErr: true},
		{endpoint: "https://user:pass@registry.example", wantErr: true},
		{endpoint: "https://registry.example/v2", wantErr: true},
		{endpoint: "https://registry.example?x=1", wantErr: true},
		{endpoint: "registry.example", wantErr: true},
		{endpoint: "", wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.endpoint, func(t *testing.T) {
			got, err := RegistryHost(c.endpoint)
			if c.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, c.want, got)
		})
	}
}
