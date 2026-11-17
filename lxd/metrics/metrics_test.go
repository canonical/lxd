package metrics

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared/entity"
)

// BenchmarkMetricSetString benchmarks the MetricSet.String method, which is called on every metrics scrape.
// The fixture simulates 10 instances each with 2 CPUs, 2 disks, and 2 filesystems to produce a
// realistic label cardinality (4–5 labels/sample) and sample count (~600 samples total).
func BenchmarkMetricSetString(b *testing.B) {
	cpuModes := []string{"iowait", "irq", "idle", "nice", "softirq", "steal", "system", "user"}
	memTypes := []MetricType{
		MemoryActiveAnonBytes, MemoryActiveBytes, MemoryActiveFileBytes,
		MemoryCachedBytes, MemoryDirtyBytes, MemoryInactiveAnonBytes,
		MemoryInactiveFileBytes, MemoryMappedBytes, MemoryRSSBytes,
		MemoryShmemBytes, MemorySwapBytes, MemoryUnevictableBytes,
		MemoryWritebackBytes,
	}

	merged := NewMetricSet(nil)
	for i := range 10 {
		instLabels := map[string]string{
			"project": "default",
			"name":    fmt.Sprintf("instance-%02d", i),
		}

		m := NewMetricSet(instLabels)

		// CPU samples: 2 CPUs × 8 modes = 16 samples, labels: {project, name, cpu, mode}
		for cpu := range 2 {
			for _, mode := range cpuModes {
				m.AddSamples(CPUSecondsTotal, Sample{
					Value:  42.0,
					Labels: map[string]string{"cpu": strconv.Itoa(cpu), "mode": mode},
				})
			}
		}

		// Disk samples: 2 disks × 4 metric types = 8 samples, labels: {project, name, device}
		for _, dev := range []string{"sda", "vdb"} {
			devLabels := map[string]string{"device": dev}
			m.AddSamples(DiskReadBytesTotal, Sample{Value: 1024, Labels: devLabels})
			m.AddSamples(DiskReadsCompletedTotal, Sample{Value: 10, Labels: devLabels})
			m.AddSamples(DiskWrittenBytesTotal, Sample{Value: 2048, Labels: devLabels})
			m.AddSamples(DiskWritesCompletedTotal, Sample{Value: 20, Labels: devLabels})
		}

		// Filesystem samples: 2 mounts × 3 metric types = 6 samples, labels: {project, name, device, fstype, mountpoint}
		for _, fs := range []struct{ dev, fstype, mount string }{
			{"sda1", "ext4", "/"},
			{"sda2", "ext4", "/home"},
		} {
			fsLabels := map[string]string{"device": fs.dev, "fstype": fs.fstype, "mountpoint": fs.mount}
			m.AddSamples(FilesystemAvailBytes, Sample{Value: 1e9, Labels: fsLabels})
			m.AddSamples(FilesystemFreeBytes, Sample{Value: 2e9, Labels: fsLabels})
			m.AddSamples(FilesystemSizeBytes, Sample{Value: 10e9, Labels: fsLabels})
		}

		// Memory samples: 13 types, labels: {project, name}
		for _, mt := range memTypes {
			m.AddSamples(mt, Sample{Value: 1e6})
		}

		merged.Merge(m)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = merged.String()
	}
}

func TestMetricSet_FilterSamples(t *testing.T) {
	labels := map[string]string{"project": "default", "name": "jammy"}
	newMetricSet := func() *MetricSet {
		m := NewMetricSet(labels)
		require.Equal(t, labels, m.labels)
		m.AddSamples(CPUSecondsTotal, Sample{Value: 10})
		require.Equal(t, []Sample{{Value: 10, Labels: labels}}, m.set[CPUSecondsTotal])
		return m
	}

	m := newMetricSet()
	filter := func(labels map[string]string) bool {
		return entity.InstanceURL(labels["project"], labels["name"]).String() == entity.InstanceURL("default", "jammy").String()
	}

	m.FilterSamples(filter)

	// Should still contain the sample
	require.Equal(t, []Sample{{Value: 10, Labels: labels}}, m.set[CPUSecondsTotal])

	m = newMetricSet()
	filter = func(labels map[string]string) bool {
		return entity.InstanceURL(labels["project"], labels["name"]).String() == entity.InstanceURL("not-default", "jammy").String()
	}

	m.FilterSamples(filter)

	// Should no longer contain the sample.
	require.Equal(t, []Sample{}, m.set[CPUSecondsTotal])

	m = NewMetricSet(map[string]string{"project": "default"})
	m.AddSamples(CPUSecondsTotal, Sample{Value: 10})

	n := NewMetricSet(map[string]string{"name": "jammy"})
	n.AddSamples(CPUSecondsTotal, Sample{Value: 20})

	m.Merge(n)

	for _, sample := range m.set[CPUSecondsTotal] {
		hasKeys := make([]string, 0, len(sample.Labels))

		for k := range sample.Labels {
			hasKeys = append(hasKeys, k)
		}

		require.Contains(t, hasKeys, "project")
	}
}

func TestMetricSet_StringEscapesLabelValues(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{
			name:  "double quote",
			value: `eth"0`,
			want:  `lxd_network_receive_bytes_total{device="eth\"0"} 1`,
		},
		{
			name:  "backslash",
			value: `eth\0`,
			want:  `lxd_network_receive_bytes_total{device="eth\\0"} 1`,
		},
		{
			name:  "newline",
			value: "eth0\ninjected_metric 42",
			want:  `lxd_network_receive_bytes_total{device="eth0\ninjected_metric 42"} 1`,
		},
		{
			name:  "combined escapes and unicode",
			value: "eth\\\"\n\u00e9",
			want:  "lxd_network_receive_bytes_total{device=\"eth\\\\\\\"\\n\u00e9\"} 1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := NewMetricSet(nil)
			m.AddSamples(NetworkReceiveBytesTotal, Sample{
				Value:  1,
				Labels: map[string]string{"device": tt.value},
			})

			out := m.String()
			require.Contains(t, out, tt.want)
			require.NotContains(t, out, "\ninjected_metric 42")

			parser := expfmt.NewTextParser(model.LegacyValidation)
			metricFamilies, err := parser.TextToMetricFamilies(strings.NewReader(out))
			require.NoError(t, err)
			require.Len(t, metricFamilies, 1)

			metricFamily := metricFamilies[MetricNames[NetworkReceiveBytesTotal]]
			require.NotNil(t, metricFamily)
			require.Len(t, metricFamily.GetMetric(), 1)
			require.Equal(t, tt.value, metricFamily.GetMetric()[0].GetLabel()[0].GetValue())
		})
	}
}

func TestMetricSet_StringSkipsInvalidUTF8Samples(t *testing.T) {
	m := NewMetricSet(nil)
	m.AddSamples(NetworkReceiveBytesTotal, Sample{
		Value:  1,
		Labels: map[string]string{"device": "eth\xff\xfe0"},
	})
	m.AddSamples(CPUSecondsTotal, Sample{
		Value:  5,
		Labels: map[string]string{"mode": "user"},
	})

	out := m.String()
	require.True(t, utf8.ValidString(out))
	require.NotContains(t, out, "\uFFFD")

	// The family header is still emitted, but carries no sample.
	require.Contains(t, out, "# TYPE "+MetricNames[NetworkReceiveBytesTotal]+" counter\n")
	require.NotContains(t, out, MetricNames[NetworkReceiveBytesTotal]+"{")

	parser := expfmt.NewTextParser(model.LegacyValidation)
	metricFamilies, err := parser.TextToMetricFamilies(strings.NewReader(out))
	require.NoError(t, err)

	// Only the unrelated metric survives the hostile label.
	require.Len(t, metricFamilies, 1)

	cpu := metricFamilies[MetricNames[CPUSecondsTotal]].GetMetric()
	require.Len(t, cpu, 1)
	require.InDelta(t, 5, cpu[0].GetCounter().GetValue(), 0)
}

// Distinct guest controlled names must not be folded onto one time series, which
// would emit conflicting samples for it instead of independent interface counters.
func TestMetricSet_StringDoesNotCollideInvalidUTF8Labels(t *testing.T) {
	m := NewMetricSet(nil)
	m.AddSamples(NetworkReceiveBytesTotal,
		Sample{Value: 1, Labels: map[string]string{"device": "bad\xffname"}},
		Sample{Value: 2, Labels: map[string]string{"device": "bad\xfename"}},
		Sample{Value: 3, Labels: map[string]string{"device": "bad\uFFFDname"}},
		Sample{Value: 4, Labels: map[string]string{"device": "eth0"}},
	)

	out := m.String()

	parser := expfmt.NewTextParser(model.LegacyValidation)
	metricFamilies, err := parser.TextToMetricFamilies(strings.NewReader(out))
	require.NoError(t, err)

	// Only the two valid names survive, each keeping its own counter.
	values := map[string]float64{}
	for _, metric := range metricFamilies[MetricNames[NetworkReceiveBytesTotal]].GetMetric() {
		device := metric.GetLabel()[0].GetValue()
		_, duplicate := values[device]
		require.False(t, duplicate, "duplicate time series for device %q", device)
		values[device] = metric.GetCounter().GetValue()
	}

	require.Equal(t, map[string]float64{"bad\uFFFDname": 3, "eth0": 4}, values)
}

// Instance metrics are JSON encoded before they reach the host, which replaces
// invalid UTF-8 and would merge distinct guest controlled names onto one key.
func TestMetrics_DropInvalidUTF8NamesSurvivesJSONTransport(t *testing.T) {
	m := Metrics{
		CPU: map[string]CPUMetrics{
			"cpu\xff":   {SecondsUser: 1},
			"cpu\uFFFD": {SecondsUser: 3},
		},
		Disk: map[string]DiskMetrics{
			"bad\xffname":   {ReadBytes: 1},
			"bad\xfename":   {ReadBytes: 2},
			"bad\uFFFDname": {ReadBytes: 3},
		},
		Network: map[string]NetworkMetrics{
			"bad\xffname":   {ReceiveBytes: 1},
			"bad\xfename":   {ReceiveBytes: 2},
			"bad\uFFFDname": {ReceiveBytes: 3},
			"eth0":          {ReceiveBytes: 4},
		},
		Filesystem: map[string]FilesystemMetrics{
			"/dev/bad\xff":  {Mountpoint: "/mnt/a", SizeBytes: 1},
			"/dev/sda":      {Mountpoint: "/mnt/bad\xff", SizeBytes: 2},
			"/dev/\uFFFDok": {Mountpoint: "/mnt/b", SizeBytes: 3},
			"/dev/sdb":      {Mountpoint: "/mnt/c", FSType: "bad\xff", SizeBytes: 4},
		},
	}

	m.DropInvalidUTF8Names()

	buf, err := json.Marshal(m)
	require.NoError(t, err)
	require.True(t, utf8.Valid(buf))

	var decoded Metrics
	require.NoError(t, json.Unmarshal(buf, &decoded))

	// The legitimate replacement character name must stay distinct from the
	// invalid ones, which are dropped rather than folded onto it.
	require.Len(t, decoded.Network, 2)
	require.Equal(t, uint64(3), decoded.Network["bad\uFFFDname"].ReceiveBytes)
	require.Equal(t, uint64(4), decoded.Network["eth0"].ReceiveBytes)
	require.Equal(t, map[string]CPUMetrics{"cpu\uFFFD": {SecondsUser: 3}}, decoded.CPU)
	require.Equal(t, map[string]DiskMetrics{"bad\uFFFDname": {ReadBytes: 3}}, decoded.Disk)

	// An invalid mountpoint is dropped too, as it becomes a label of its own.
	require.Len(t, decoded.Filesystem, 1)
	require.Equal(t, uint64(3), decoded.Filesystem["/dev/\uFFFDok"].SizeBytes)

	set, err := MetricSetFromAPI(&decoded, nil)
	require.NoError(t, err)

	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(set.String()))
	require.NoError(t, err)

	network := families[MetricNames[NetworkReceiveBytesTotal]].GetMetric()
	require.Len(t, network, 2)
	values := map[string]float64{}
	for _, sample := range network {
		device := sample.GetLabel()[0].GetValue()
		_, duplicate := values[device]
		require.False(t, duplicate, "duplicate time series for device %q", device)
		values[device] = sample.GetCounter().GetValue()
	}

	require.Equal(t, map[string]float64{"bad\uFFFDname": 3, "eth0": 4}, values)
}

func TestMetricSetFromAPI_EscapesGuestControlledLabels(t *testing.T) {
	m, err := MetricSetFromAPI(&Metrics{
		Filesystem: map[string]FilesystemMetrics{
			`/dev/disk"`: {
				Mountpoint: "/mnt/a\",sev=\"0\ninjected_metric 42",
				FSType:     "ext4",
				SizeBytes:  1,
			},
		},
		Network: map[string]NetworkMetrics{
			"eth0\ninjected_metric 42": {
				ReceiveBytes: 1,
			},
		},
	}, nil)
	require.NoError(t, err)

	parser := expfmt.NewTextParser(model.LegacyValidation)
	metricFamilies, err := parser.TextToMetricFamilies(strings.NewReader(m.String()))
	require.NoError(t, err)
	require.NotContains(t, metricFamilies, "injected_metric")

	filesystem := metricFamilies[MetricNames[FilesystemSizeBytes]].GetMetric()
	require.Len(t, filesystem, 1)
	filesystemLabels := make(map[string]string)
	for _, label := range filesystem[0].GetLabel() {
		filesystemLabels[label.GetName()] = label.GetValue()
	}

	require.Equal(t, `/dev/disk"`, filesystemLabels["device"])
	require.Equal(t, "ext4", filesystemLabels["fstype"])
	require.Equal(t, "/mnt/a\",sev=\"0\ninjected_metric 42", filesystemLabels["mountpoint"])

	network := metricFamilies[MetricNames[NetworkReceiveBytesTotal]].GetMetric()
	require.Len(t, network, 1)
	require.Equal(t, "eth0\ninjected_metric 42", network[0].GetLabel()[0].GetValue())
}

func TestMetricSet_ReplicatorMetricsAreGauges(t *testing.T) {
	tests := []struct {
		name       string
		metricType MetricType
		sample     Sample
		wantLine   string
	}{
		{
			name:       "replicator count per project",
			metricType: Replicators,
			sample:     Sample{Labels: map[string]string{"project": "default"}, Value: 2},
			wantLine:   `lxd_replicators{project="default"} 2`,
		},
		{
			name:       "last run status is one-hot encoded",
			metricType: ReplicatorLastRunStatus,
			sample:     Sample{Labels: map[string]string{"project": "default", "name": "r1", "status": "Failed"}, Value: 1},
			wantLine:   `lxd_replicator_last_run_status{name="r1",project="default",status="Failed"} 1`,
		},
		{
			name:       "last success timestamp",
			metricType: ReplicatorLastSuccessTimestamp,
			sample:     Sample{Labels: map[string]string{"project": "default", "name": "r1"}, Value: 1750000000},
			wantLine:   `lxd_replicator_last_success_timestamp{name="r1",project="default"} 1.75e+09`,
		},
		{
			name:       "last success oldest snapshot timestamp",
			metricType: ReplicatorLastSuccessOldestSnapshotTimestamp,
			sample:     Sample{Labels: map[string]string{"project": "default", "name": "r1"}, Value: 1749999000},
			wantLine:   `lxd_replicator_last_success_oldest_snapshot_timestamp{name="r1",project="default"} 1.749999e+09`,
		},
		{
			name:       "never succeeded is reported as zero rather than omitted",
			metricType: ReplicatorLastSuccessTimestamp,
			sample:     Sample{Labels: map[string]string{"project": "default", "name": "r1"}, Value: 0},
			wantLine:   `lxd_replicator_last_success_timestamp{name="r1",project="default"} 0`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := NewMetricSet(nil)
			m.AddSamples(tt.metricType, tt.sample)

			out := m.String()

			// The values of all four metrics can decrease, so they must not be declared as counters.
			require.Contains(t, out, "# TYPE "+MetricNames[tt.metricType]+" gauge")
			require.Contains(t, out, tt.wantLine)
		})
	}
}

func TestMetricSet_StringMetricFamilies(t *testing.T) {
	m := NewMetricSet(nil)
	require.Equal(t, "# EOF\n", m.String())
	m.AddSamples(CPUSecondsTotal)
	require.Equal(t, MetricHeaders[CPUSecondsTotal]+"\n# TYPE "+MetricNames[CPUSecondsTotal]+" counter\n# EOF\n", m.String())

	for metricType := range MetricNames {
		m.AddSamples(metricType, Sample{Value: 1})
	}

	out := m.String()
	require.True(t, strings.HasSuffix(out, "# EOF\n"))
	require.Equal(t, 1, strings.Count(out, "# EOF\n"))
	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(out))
	require.NoError(t, err)
	require.Len(t, families, len(MetricNames))

	for metricType, name := range MetricNames {
		family := families[name]
		require.NotNil(t, family)
		require.Equal(t, MetricHeaders[metricType], "# HELP "+name+" "+family.GetHelp())
		require.Len(t, family.GetMetric(), 1)
	}
}

func TestMetricSet_StringEmptyFamilies(t *testing.T) {
	tests := []struct {
		metricType MetricType
		typeName   string
	}{
		{CPUSecondsTotal, "counter"},
		{MemoryActiveBytes, "gauge"},
	}

	for _, tt := range tests {
		t.Run(MetricNames[tt.metricType], func(t *testing.T) {
			m := NewMetricSet(nil)
			m.AddSamples(tt.metricType)
			want := MetricHeaders[tt.metricType] + "\n# TYPE " + MetricNames[tt.metricType] + " " + tt.typeName + "\n# EOF\n"
			require.Equal(t, want, m.String())

			m.AddSamples(tt.metricType, Sample{Labels: map[string]string{"device": "bad\xff"}, Value: 1})
			require.Equal(t, want, m.String())

			m.AddSamples(tt.metricType, Sample{Value: 2})
			m.FilterSamples(func(map[string]string) bool { return false })
			require.Equal(t, want, m.String())
		})
	}
}

func TestMetricSet_StringLabelSets(t *testing.T) {
	m := NewMetricSet(nil)
	m.AddSamples(NetworkReceiveBytesTotal,
		Sample{Value: 1},
		Sample{Value: 2, Labels: map[string]string{"device": "eth0"}},
		Sample{Value: 3, Labels: map[string]string{"project": "default", "device": "eth1", "name": "c1"}},
		Sample{Value: 4, Labels: map[string]string{"project": "default", "device": "bad\xff", "name": "c1"}},
		Sample{Value: 5, Labels: map[string]string{"device": "eth2"}},
		Sample{Value: 6},
	)

	out := m.String()
	require.Contains(t, out, "lxd_network_receive_bytes_total 1\n")
	require.Contains(t, out, "lxd_network_receive_bytes_total{device=\"eth0\"} 2\n")
	require.Contains(t, out, "lxd_network_receive_bytes_total{device=\"eth1\",name=\"c1\",project=\"default\"} 3\n")
	require.Contains(t, out, "lxd_network_receive_bytes_total{device=\"eth2\"} 5\n")
	require.Contains(t, out, "lxd_network_receive_bytes_total 6\n")

	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(out))
	require.NoError(t, err)
	require.Len(t, families[MetricNames[NetworkReceiveBytesTotal]].GetMetric(), 5)
}

func TestMetricSet_StringConcurrent(t *testing.T) {
	m := NewMetricSet(nil)
	for _, metricType := range []MetricType{CPUSecondsTotal, MemoryActiveBytes} {
		for i := range 10 {
			m.AddSamples(metricType, Sample{
				Value:  float64(i),
				Labels: map[string]string{"device": fmt.Sprintf("dev-%d", i), "name": "guest\\\"\n"},
			})
		}
	}

	want := m.String()
	for i := range 8 {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			for range 10 {
				require.Equal(t, want, m.String())
			}
		})
	}
}

func TestMetricSet_StringValues(t *testing.T) {
	for _, metricType := range []MetricType{CPUSecondsTotal, MemoryActiveBytes} {
		for _, value := range []float64{0, -0.5, 1.75e9, math.Inf(1), math.Inf(-1), math.NaN()} {
			m := NewMetricSet(nil)
			m.AddSamples(metricType, Sample{Value: value})

			parser := expfmt.NewTextParser(model.LegacyValidation)
			families, err := parser.TextToMetricFamilies(strings.NewReader(m.String()))
			require.NoError(t, err)
			metrics := families[MetricNames[metricType]].GetMetric()
			require.Len(t, metrics, 1)

			got := metrics[0].GetCounter().GetValue()
			if metricType == MemoryActiveBytes {
				got = metrics[0].GetGauge().GetValue()
			}

			if math.IsNaN(value) {
				require.True(t, math.IsNaN(got))
			} else {
				require.Equal(t, value, got)
			}
		}
	}
}
