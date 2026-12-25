package device

import "testing"

func TestNormalizePCIBDF(t *testing.T) {
	cases := []struct {
		name   string
		raw    string
		want   string
		wantOK bool
	}{
		{name: "canonical lowercase", raw: "0000:07:00.0", want: "0000:07:00.0", wantOK: true},
		{name: "mixed case with whitespace", raw: "  0000:AB:1F.7 \n", want: "0000:ab:1f.7", wantOK: true},
		{name: "short domain padded to 4 hex digits", raw: "0:07:00.0", want: "0000:07:00.0", wantOK: true},
		{name: "non-zero short domain", raw: "1a:07:00.2", want: "001a:07:00.2", wantOK: true},
		{name: "8-digit zero domain collapses to 4 hex digits", raw: "00000000:07:00.0", want: "0000:07:00.0", wantOK: true},
		{name: "32-bit domain above 16-bit preserves digits", raw: "00010000:07:00.0", want: "10000:07:00.0", wantOK: true},
		{name: "full 8-digit 32-bit domain", raw: "1234ABCD:ff:1f.7", want: "1234abcd:ff:1f.7", wantOK: true},
		{name: "omitted domain defaults to 0000", raw: "07:00.0", want: "0000:07:00.0", wantOK: true},
		{name: "omitted function defaults to 0", raw: "0000:07:00", want: "0000:07:00.0", wantOK: true},
		{name: "omitted domain and function", raw: "07:1f", want: "0000:07:1f.0", wantOK: true},
		{name: "single-digit bus and device", raw: "0:7:a.1", want: "0000:07:0a.1", wantOK: true},

		{name: "empty", raw: "", wantOK: false},
		{name: "whitespace only", raw: "   ", wantOK: false},
		{name: "missing colon", raw: "00000700.0", wantOK: false},
		{name: "too many colons", raw: "0000:00:07:00.0", wantOK: false},
		{name: "domain exceeds 8 hex digits", raw: "100000000:07:00.0", wantOK: false},
		{name: "empty domain segment", raw: ":07:00.0", wantOK: false},
		{name: "non-hex domain", raw: "000g:07:00.0", wantOK: false},
		{name: "bus exceeds ff", raw: "0000:100:00.0", wantOK: false},
		{name: "empty bus", raw: "0000::00.0", wantOK: false},
		{name: "device exceeds 1f", raw: "0000:07:20.0", wantOK: false},
		{name: "device ff rejected", raw: "0000:07:ff.0", wantOK: false},
		{name: "empty device", raw: "0000:07:.0", wantOK: false},
		{name: "function exceeds 7", raw: "0000:07:00.8", wantOK: false},
		{name: "function hex a rejected", raw: "0000:07:00.a", wantOK: false},
		{name: "trailing dot with empty function", raw: "0000:07:00.", wantOK: false},
		{name: "two-digit function rejected", raw: "0000:07:00.00", wantOK: false},
		{name: "extra dot in function", raw: "0000:07:00.0.1", wantOK: false},
		{name: "negative sign rejected", raw: "-0:07:00.0", wantOK: false},
		{name: "0x prefix rejected", raw: "0x00:07:00.0", wantOK: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := NormalizePCIBDF(tc.raw)
			if ok != tc.wantOK || got != tc.want {
				t.Errorf("NormalizePCIBDF(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}
