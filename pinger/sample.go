// Copyright 2026 The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package pinger

import "github.com/prometheus/snmp_exporter/sample"

// Metric name suffixes matching network_exporter (mục 11.7). MetricPrefix is
// prepended so operators can namespace them (e.g. "snmpcollector_") without
// forking the field names.
const (
	metricStatus       = "ping_status"
	metricRTTSeconds   = "ping_rtt_seconds"
	metricLossPercent  = "ping_loss_percent"
	metricSentCount    = "ping_rtt_snt_count"
	metricSentFailures = "ping_rtt_snt_fail_count"
	metricSentSeconds  = "ping_rtt_snt_seconds"

	targetLabel = "target"
	typeLabel   = "type"
)

// CounterTotals accumulates the counter-typed ping metrics across probe
// cycles for one device. Prometheus counters must be monotonically
// increasing, so the ping scheduler keeps one CounterTotals per device and
// resets it only when the collector restarts (mục 11.7).
type CounterTotals struct {
	SentCount     uint64
	SentFailCount uint64
	SentSeconds   float64
}

// Add returns the totals after folding in one probe cycle.
func (t CounterTotals) Add(result Result) CounterTotals {
	t.SentCount += uint64(result.Sent)
	t.SentFailCount += uint64(result.Sent - result.Received)
	t.SentSeconds += result.Stats.Sum
	return t
}

// BuildSamples converts one probe result and the running counter totals into
// the internal sample model. Labels must already contain the device's
// external labels; BuildSamples adds the "target" label and does not mutate
// the input map.
func BuildSamples(result Result, totals CounterTotals, metricPrefix, deviceID, pollID string, labels map[string]string, timestampMillis int64) []sample.Sample {
	base := sample.CloneLabels(labels)
	if base == nil {
		base = make(map[string]string, 1)
	}
	base[targetLabel] = result.Target

	status := 0.0
	if result.Received > 0 {
		status = 1.0
	}

	samples := []sample.Sample{
		gaugeSample(metricPrefix+metricStatus, status, base, deviceID, pollID, timestampMillis),
		gaugeSample(metricPrefix+metricLossPercent, result.LossPercent, base, deviceID, pollID, timestampMillis),
		counterSample(metricPrefix+metricSentCount, float64(totals.SentCount), base, deviceID, pollID, timestampMillis),
		counterSample(metricPrefix+metricSentFailures, float64(totals.SentFailCount), base, deviceID, pollID, timestampMillis),
		counterSample(metricPrefix+metricSentSeconds, totals.SentSeconds, base, deviceID, pollID, timestampMillis),
	}
	for _, bucket := range rttBuckets(result.Stats) {
		rttLabels := sample.CloneLabels(base)
		rttLabels[typeLabel] = bucket.name
		samples = append(samples, gaugeSample(metricPrefix+metricRTTSeconds, bucket.value, rttLabels, deviceID, pollID, timestampMillis))
	}
	return samples
}

type rttBucket struct {
	name  string
	value float64
}

func rttBuckets(stats RTTStats) []rttBucket {
	return []rttBucket{
		{"best", stats.Best},
		{"worst", stats.Worst},
		{"mean", stats.Mean},
		{"sum", stats.Sum},
		{"sd", stats.SD},
		{"usd", stats.USD},
		{"csd", stats.CSD},
		{"range", stats.Range},
	}
}

func gaugeSample(name string, value float64, labels map[string]string, deviceID, pollID string, timestampMillis int64) sample.Sample {
	return sample.Sample{
		Name:      name,
		Value:     value,
		Timestamp: timestampMillis,
		Labels:    labels,
		Type:      sample.MetricGauge,
		DeviceID:  deviceID,
		PollID:    pollID,
	}
}

func counterSample(name string, value float64, labels map[string]string, deviceID, pollID string, timestampMillis int64) sample.Sample {
	return sample.Sample{
		Name:      name,
		Value:     value,
		Timestamp: timestampMillis,
		Labels:    labels,
		Type:      sample.MetricCounter,
		DeviceID:  deviceID,
		PollID:    pollID,
	}
}
