package main

import (
	"strings"
	"testing"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/metrics"
)

func TestParseMemoryMetricsSwapUsage(t *testing.T) {
	const memory = "MemTotal: 2097152 kB\nMemFree: 524288 kB\nMemAvailable: 1048576 kB\nCached: 262144 kB\n"
	tests := []struct {
		name string
		swap string
		want uint64
	}{
		{
			name: "no swap configured",
			swap: "SwapCached: 0 kB\nSwapTotal: 0 kB\nSwapFree: 0 kB\n",
			want: 0,
		},
		{
			name: "unused swap",
			swap: "SwapCached: 0 kB\nSwapTotal: 1048576 kB\nSwapFree: 1048576 kB\n",
			want: 0,
		},
		{
			name: "used swap without cached pages",
			swap: "SwapCached: 0 kB\nSwapTotal: 1048576 kB\nSwapFree: 524288 kB\n",
			want: 512 * 1024 * 1024,
		},
		{
			name: "used swap with cached pages",
			swap: "SwapCached: 65536 kB\nSwapTotal: 1048576 kB\nSwapFree: 786432 kB\n",
			want: 256 * 1024 * 1024,
		},
		{
			name: "fully used swap",
			swap: "SwapCached: 0 kB\nSwapTotal: 1048576 kB\nSwapFree: 0 kB\n",
			want: 1024 * 1024 * 1024,
		},
		{
			name: "field order independent",
			swap: "SwapFree: 524288 kB\nSwapTotal: 1048576 kB\nSwapCached: 65536 kB\n",
			want: 512 * 1024 * 1024,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mem, err := parseMemoryMetrics([]byte(memory + tt.swap))
			require.NoError(t, err)
			require.Equal(t, uint64(1024*1024*1024), mem.RSSBytes)
			require.Equal(t, uint64(256*1024*1024), mem.CachedBytes)

			set, err := metrics.MetricSetFromAPI(&metrics.Metrics{Memory: mem}, nil)
			require.NoError(t, err)

			parser := expfmt.NewTextParser(model.LegacyValidation)
			families, err := parser.TextToMetricFamilies(strings.NewReader(set.String()))
			require.NoError(t, err)

			family := families[metrics.MetricNames[metrics.MemorySwapBytes]]
			require.NotNil(t, family)
			require.Len(t, family.GetMetric(), 1)
			require.Equal(t, float64(tt.want), family.GetMetric()[0].GetGauge().GetValue())
		})
	}
}
