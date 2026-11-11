package metrics

import (
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"google.golang.org/protobuf/proto"
)

// NewMetricSet returns a new MetricSet.
func NewMetricSet(labels map[string]string) *MetricSet {
	out := MetricSet{set: make(map[MetricType][]Sample)}

	if labels != nil {
		out.labels = labels
	} else {
		out.labels = make(map[string]string)
	}

	return &out
}

// FilterSamples filters the existing samples based on the provided check.
// When checking a sample for permission its labels get passed into the check function
// so that the samples relation to specific identity types can be used for verification.
func (m *MetricSet) FilterSamples(permissionCheck func(labels map[string]string) bool) {
	for metricType, samples := range m.set {
		allowedSamples := make([]Sample, 0, len(samples))
		for _, s := range samples {
			if permissionCheck(s.Labels) {
				allowedSamples = append(allowedSamples, s)
			}
		}

		m.set[metricType] = allowedSamples
	}
}

// AddSamples adds samples of the type metricType to the MetricSet.
func (m *MetricSet) AddSamples(metricType MetricType, samples ...Sample) {
	for i := range samples {
		// Add global labels to samples
		for labelName, labelValue := range m.labels {
			// Ensure we always have a valid Labels map
			if samples[i].Labels == nil {
				samples[i].Labels = make(map[string]string)
			}

			samples[i].Labels[labelName] = labelValue
		}
	}

	m.set[metricType] = append(m.set[metricType], samples...)
}

// Merge merges two MetricSets. Missing labels from m's samples are added to all samples in n.
func (m *MetricSet) Merge(metricSet *MetricSet) {
	if metricSet == nil {
		return
	}

	for metricType := range metricSet.set {
		for _, sample := range metricSet.set[metricType] {
			// Add missing labels from m.
			for k, v := range m.labels {
				_, ok := sample.Labels[k]
				if !ok {
					sample.Labels[k] = v
				}
			}

			m.set[metricType] = append(m.set[metricType], sample)
		}
	}
}

// DropInvalidUTF8Names removes invalid guest controlled label values before JSON encoding can replace them.
func (m *Metrics) DropInvalidUTF8Names() {
	maps.DeleteFunc(m.CPU, func(name string, _ CPUMetrics) bool { return !utf8.ValidString(name) })
	maps.DeleteFunc(m.Disk, func(name string, _ DiskMetrics) bool { return !utf8.ValidString(name) })
	maps.DeleteFunc(m.Network, func(name string, _ NetworkMetrics) bool { return !utf8.ValidString(name) })
	maps.DeleteFunc(m.Filesystem, func(device string, fs FilesystemMetrics) bool {
		return !utf8.ValidString(device) || !utf8.ValidString(fs.Mountpoint) || !utf8.ValidString(fs.FSType)
	})
}

func newMetricFamily(metricType MetricType, familyType dto.MetricType, samples []Sample, labelNames []string) (*dto.MetricFamily, []string) {
	name := MetricNames[metricType]
	family := &dto.MetricFamily{
		Name:   proto.String(name),
		Help:   proto.String(strings.TrimPrefix(MetricHeaders[metricType], "# HELP "+name+" ")),
		Type:   familyType.Enum(),
		Metric: make([]*dto.Metric, 0, len(samples)),
	}

	metrics := make([]dto.Metric, len(samples))
	var gauges []dto.Gauge
	var counters []dto.Counter
	if familyType == dto.MetricType_GAUGE {
		gauges = make([]dto.Gauge, len(samples))
	} else {
		counters = make([]dto.Counter, len(samples))
	}

	labelCount := 0
	for _, sample := range samples {
		labelCount += len(sample.Labels)
	}

	// DTO label fields are pointers. Store names and values in one stable slice,
	// then point label pairs and each metric's label slice into preallocated
	// backing arrays to avoid per-label allocations.
	labelPairs := make([]dto.LabelPair, labelCount)
	labelPointers := make([]*dto.LabelPair, labelCount)
	labelStrings := make([]string, 2*labelCount)
	labelOffset := 0

	for i := range samples {
		sample := &samples[i]
		validLabels := true
		for _, value := range sample.Labels {
			if !utf8.ValidString(value) {
				validLabels = false
				break
			}
		}

		if !validLabels {
			continue
		}

		labelNames = labelNames[:0]
		for name := range sample.Labels {
			labelNames = append(labelNames, name)
		}

		slices.Sort(labelNames)

		metric := &metrics[i]
		metric.Label = labelPointers[labelOffset : labelOffset+len(labelNames)]
		for _, labelName := range labelNames {
			labelStrings[2*labelOffset] = labelName
			labelStrings[2*labelOffset+1] = sample.Labels[labelName]
			labelPairs[labelOffset].Name = &labelStrings[2*labelOffset]
			labelPairs[labelOffset].Value = &labelStrings[2*labelOffset+1]
			labelPointers[labelOffset] = &labelPairs[labelOffset]
			labelOffset++
		}

		if familyType == dto.MetricType_GAUGE {
			gauges[i].Value = &sample.Value
			metric.Gauge = &gauges[i]
		} else {
			counters[i].Value = &sample.Value
			metric.Counter = &counters[i]
		}

		family.Metric = append(family.Metric, metric)
	}

	return family, labelNames[:0]
}

// String validates samples and serializes them in Prometheus text exposition format.
func (m *MetricSet) String() string {
	var out strings.Builder
	var labelNames []string
	gaugeMetrics := []MetricType{
		ProcsTotal,
		CPUs,
		GoGoroutines,
		GoHeapObjects,
		Instances,
		APIOngoingRequests,
		Replicators,
		ReplicatorLastRunStatus,
		ReplicatorLastSuccessTimestamp,
		ReplicatorLastSuccessOldestSnapshotTimestamp,
	}

	for _, metricType := range slices.Sorted(maps.Keys(m.set)) {
		// ProcsTotal is a gauge according to the OpenMetrics spec as its value can decrease.
		familyType := dto.MetricType_COUNTER
		if slices.Contains(gaugeMetrics, metricType) || strings.HasSuffix(MetricNames[metricType], "_bytes") {
			familyType = dto.MetricType_GAUGE
		}

		name := MetricNames[metricType]
		var family *dto.MetricFamily
		family, labelNames = newMetricFamily(metricType, familyType, m.set[metricType], labelNames)
		if len(family.Metric) == 0 {
			// Preserve metadata-only families, which MetricFamilyToText rejects.
			out.WriteString(MetricHeaders[metricType])
			out.WriteString("\n# TYPE ")
			out.WriteString(name)
			out.WriteByte(' ')
			out.WriteString(strings.ToLower(familyType.String()))
			out.WriteByte('\n')
			continue
		}

		_, err := expfmt.MetricFamilyToText(&out, family)
		if err != nil {
			return ""
		}
	}

	// Preserve the terminator emitted by the existing metrics endpoint.
	_, err := expfmt.FinalizeOpenMetrics(&out)
	if err != nil {
		return ""
	}

	return out.String()
}

// MetricSetFromAPI converts api.Metrics to a MetricSet, and returns it.
func MetricSetFromAPI(metrics *Metrics, labels map[string]string) (*MetricSet, error) {
	set := NewMetricSet(labels)

	// CPU stats
	for dev, stats := range metrics.CPU {
		getLabels := func(mode string) map[string]string {
			labels := map[string]string{"mode": mode}
			cpu, found := strings.CutPrefix(dev, "cpu")
			if found {
				labels["cpu"] = cpu
			}

			return labels
		}

		set.AddSamples(CPUSecondsTotal,
			Sample{
				Value:  stats.SecondsIOWait,
				Labels: getLabels("iowait"),
			},
			Sample{
				Value:  stats.SecondsIRQ,
				Labels: getLabels("irq"),
			},
			Sample{
				Value:  stats.SecondsIdle,
				Labels: getLabels("idle"),
			},
			Sample{
				Value:  stats.SecondsNice,
				Labels: getLabels("nice"),
			},
			Sample{
				Value:  stats.SecondsSoftIRQ,
				Labels: getLabels("softirq"),
			},
			Sample{
				Value:  stats.SecondsSteal,
				Labels: getLabels("steal"),
			},
			Sample{
				Value:  stats.SecondsSystem,
				Labels: getLabels("system"),
			},
			Sample{
				Value:  stats.SecondsUser,
				Labels: getLabels("user"),
			},
		)
	}

	// CPUs
	set.AddSamples(CPUs, Sample{Value: float64(metrics.CPUs)})

	// Disk stats
	for dev, stats := range metrics.Disk {
		labels := map[string]string{"device": dev}

		set.AddSamples(DiskReadBytesTotal, Sample{Value: float64(stats.ReadBytes), Labels: labels})
		set.AddSamples(DiskReadsCompletedTotal, Sample{Value: float64(stats.ReadsCompleted), Labels: labels})
		set.AddSamples(DiskWritesCompletedTotal, Sample{Value: float64(stats.WritesCompleted), Labels: labels})
		set.AddSamples(DiskWrittenBytesTotal, Sample{Value: float64(stats.WrittenBytes), Labels: labels})
	}

	// Filesystem stats
	for dev, stats := range metrics.Filesystem {
		labels := map[string]string{"device": dev, "fstype": stats.FSType, "mountpoint": stats.Mountpoint}

		set.AddSamples(FilesystemAvailBytes, Sample{Value: float64(stats.AvailableBytes), Labels: labels})
		set.AddSamples(FilesystemFreeBytes, Sample{Value: float64(stats.FreeBytes), Labels: labels})
		set.AddSamples(FilesystemSizeBytes, Sample{Value: float64(stats.SizeBytes), Labels: labels})
	}

	// Memory stats
	set.AddSamples(MemoryActiveAnonBytes, Sample{Value: float64(metrics.Memory.ActiveAnonBytes)})
	set.AddSamples(MemoryActiveBytes, Sample{Value: float64(metrics.Memory.ActiveBytes)})
	set.AddSamples(MemoryActiveFileBytes, Sample{Value: float64(metrics.Memory.ActiveFileBytes)})
	set.AddSamples(MemoryCachedBytes, Sample{Value: float64(metrics.Memory.CachedBytes)})
	set.AddSamples(MemoryDirtyBytes, Sample{Value: float64(metrics.Memory.DirtyBytes)})
	set.AddSamples(MemoryHugePagesFreeBytes, Sample{Value: float64(metrics.Memory.HugepagesFreeBytes)})
	set.AddSamples(MemoryHugePagesTotalBytes, Sample{Value: float64(metrics.Memory.HugepagesTotalBytes)})
	set.AddSamples(MemoryInactiveAnonBytes, Sample{Value: float64(metrics.Memory.InactiveAnonBytes)})
	set.AddSamples(MemoryInactiveBytes, Sample{Value: float64(metrics.Memory.InactiveBytes)})
	set.AddSamples(MemoryInactiveFileBytes, Sample{Value: float64(metrics.Memory.InactiveFileBytes)})
	set.AddSamples(MemoryMappedBytes, Sample{Value: float64(metrics.Memory.MappedBytes)})
	set.AddSamples(MemoryMemAvailableBytes, Sample{Value: float64(metrics.Memory.MemAvailableBytes)})
	set.AddSamples(MemoryMemFreeBytes, Sample{Value: float64(metrics.Memory.MemFreeBytes)})
	set.AddSamples(MemoryMemTotalBytes, Sample{Value: float64(metrics.Memory.MemTotalBytes)})
	set.AddSamples(MemoryRSSBytes, Sample{Value: float64(metrics.Memory.RSSBytes)})
	set.AddSamples(MemoryShmemBytes, Sample{Value: float64(metrics.Memory.ShmemBytes)})
	set.AddSamples(MemorySReclaimableBytes, Sample{Value: float64(metrics.Memory.SReclaimableBytes)})
	set.AddSamples(MemorySwapBytes, Sample{Value: float64(metrics.Memory.SwapBytes)})
	set.AddSamples(MemoryUnevictableBytes, Sample{Value: float64(metrics.Memory.UnevictableBytes)})
	set.AddSamples(MemoryWritebackBytes, Sample{Value: float64(metrics.Memory.WritebackBytes)})
	set.AddSamples(MemoryOOMKillsTotal, Sample{Value: float64(metrics.Memory.OOMKills)})

	// Network stats
	for dev, stats := range metrics.Network {
		labels := map[string]string{"device": dev}

		set.AddSamples(NetworkReceiveBytesTotal, Sample{Value: float64(stats.ReceiveBytes), Labels: labels})
		set.AddSamples(NetworkReceiveDropTotal, Sample{Value: float64(stats.ReceiveDrop), Labels: labels})
		set.AddSamples(NetworkReceiveErrsTotal, Sample{Value: float64(stats.ReceiveErrors), Labels: labels})
		set.AddSamples(NetworkReceivePacketsTotal, Sample{Value: float64(stats.ReceivePackets), Labels: labels})
		set.AddSamples(NetworkTransmitBytesTotal, Sample{Value: float64(stats.TransmitBytes), Labels: labels})
		set.AddSamples(NetworkTransmitDropTotal, Sample{Value: float64(stats.TransmitDrop), Labels: labels})
		set.AddSamples(NetworkTransmitErrsTotal, Sample{Value: float64(stats.TransmitErrors), Labels: labels})
		set.AddSamples(NetworkTransmitPacketsTotal, Sample{Value: float64(stats.TransmitPackets), Labels: labels})
	}

	// Procs stats
	set.AddSamples(ProcsTotal, Sample{Value: float64(metrics.ProcessesTotal)})

	return set, nil
}
