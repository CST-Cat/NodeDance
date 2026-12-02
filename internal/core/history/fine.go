package history

import (
	"time"

	"github.com/CST-Cat/NodeDance/internal/protocol"
)

const FineInterval = 5 * time.Second
const FineRetention = 24 * time.Hour
const FineMaxRange = 4 * time.Hour

func fineObservations(dst []historySample, record snapshotWrite) []historySample {
	snapshot := record.snapshot
	interval := 5
	if snapshot.Host != nil && snapshot.Host.FastIntervalSeconds > 0 {
		interval = snapshot.Host.FastIntervalSeconds
	}
	add := func(key string, status protocol.MetricStatus, sampled time.Time, age int64, value float64) {
		if status != protocol.MetricKnown || sampled.IsZero() || age < 0 || age > int64(interval)*3000 || !finite(value) || value < 0 {
			return
		}
		bucket := record.received.Add(-time.Duration(age) * time.Millisecond).Truncate(FineInterval).Unix()
		dst = append(dst, historySample{metric: metricIdentity{record.node, key}, bucket: bucket, value: value, sampledAt: sampled, fine: true})
	}
	net := snapshot.Network.Summary
	if net.Value != nil {
		add("network.received_bytes_per_second", net.Status, net.SampledAt, net.SampleAgeMillis, net.Value.ReceivedBytesPerSecond)
		add("network.sent_bytes_per_second", net.Status, net.SampledAt, net.SampleAgeMillis, net.Value.SentBytesPerSecond)
	}
	if snapshot.Host != nil && snapshot.Host.DiskIO != nil {
		disk := snapshot.Host.DiskIO
		if disk.Value != nil {
			add("disk.read_bytes_per_second", disk.Status, disk.SampledAt, disk.SampleAgeMillis, disk.Value.ReadBytesPerSecond)
			add("disk.write_bytes_per_second", disk.Status, disk.SampledAt, disk.SampleAgeMillis, disk.Value.WriteBytesPerSecond)
		}
	}
	return dst
}
