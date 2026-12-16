package catalogui

import "testing"

func TestModelMemoryOptions(t *testing.T) {
	for _, test := range []struct {
		name           string
		totalGiB       uint64
		preset, custom string
		want           int64
		wantError      bool
	}{
		{name: "storage default", totalGiB: 16},
		{name: "storage only ignores custom input", totalGiB: 16, preset: "storage", custom: "invalid"},
		{name: "light", totalGiB: 18, preset: "light", want: 4608},
		{name: "more", totalGiB: 18, preset: "more", want: 9216},
		{name: "custom", totalGiB: 16, preset: "custom", custom: "850", want: 850},
		{name: "custom over detected memory", totalGiB: 16, preset: "custom", custom: "16385", wantError: true},
		{name: "unavailable memory detection", preset: "light", wantError: true},
		{name: "custom with unknown RAM", preset: "custom", custom: "850", want: 850},
		{name: "legacy weight input", totalGiB: 16, custom: "700", want: 700},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := modelMemoryOptions(test.totalGiB<<30).weightsMiB(test.preset, test.custom)
			if (err != nil) != test.wantError || got != test.want {
				t.Fatalf("weights = %d, err = %v; want %d, error = %t", got, err, test.want, test.wantError)
			}
		})
	}
}

func TestCPUThreadOptions(t *testing.T) {
	for _, test := range []struct {
		name           string
		available      int
		preset, custom string
		want           int
		wantError      bool
	}{
		{name: "default is light", available: 11, want: 2},
		{name: "explicit light", available: 11, preset: "light", want: 2},
		{name: "more compute", available: 11, preset: "more", want: 5},
		{name: "minimum of one", available: 1, preset: "light", want: 1},
		{name: "custom capacity", available: 11, preset: "custom", custom: "11", want: 11},
		{name: "preset ignores inactive custom field", available: 11, preset: "light", custom: "obsolete", want: 2},
		{name: "custom is required", available: 11, preset: "custom", wantError: true},
		{name: "custom cannot be zero", available: 11, preset: "custom", custom: "0", wantError: true},
		{name: "custom upper bound", available: 11, preset: "custom", custom: "12", wantError: true},
		{name: "legacy automatic", available: 11, custom: "0", want: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := cpuOptions(test.available).threads(test.preset, test.custom)
			if (err != nil) != test.wantError || got != test.want {
				t.Fatalf("threads = %d, err = %v; want %d, error = %t", got, err, test.want, test.wantError)
			}
		})
	}
}
