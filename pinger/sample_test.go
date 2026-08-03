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

import (
	"testing"

	"github.com/prometheus/snmp_exporter/sample"
)

func TestCounterTotalsAdd(t *testing.T) {
	var totals CounterTotals
	first := Result{Sent: 5, Received: 4, Stats: RTTStats{Sum: 0.04}}
	totals = totals.Add(first)
	if totals.SentCount != 5 || totals.SentFailCount != 1 || totals.SentSeconds != 0.04 {
		t.Fatalf("totals after first cycle = %#v", totals)
	}

	second := Result{Sent: 5, Received: 5, Stats: RTTStats{Sum: 0.05}}
	totals = totals.Add(second)
	if totals.SentCount != 10 || totals.SentFailCount != 1 || !almostEqual(totals.SentSeconds, 0.09) {
		t.Fatalf("totals after second cycle = %#v, want cumulative 10/1/0.09", totals)
	}
}

func TestBuildSamplesNamesLabelsAndTypes(t *testing.T) {
	result := Result{
		Target:      "192.0.2.1",
		Sent:        5,
		Received:    4,
		LossPercent: 20,
		Stats:       RTTStats{Best: 0.01, Worst: 0.03, Mean: 0.02, Sum: 0.08, SD: 1e-4, USD: 0.01, CSD: 0.012, Range: 0.02},
	}
	totals := CounterTotals{SentCount: 100, SentFailCount: 3, SentSeconds: 1.5}
	labels := map[string]string{"site": "dc01"}

	samples := BuildSamples(result, totals, "", "core-switch-01", "poll-1", labels, 1000)

	byName := map[string][]sample.Sample{}
	for _, s := range samples {
		byName[s.Name] = append(byName[s.Name], s)
		if err := s.Validate(); err != nil {
			t.Fatalf("sample %+v failed Validate(): %v", s, err)
		}
		if s.DeviceID != "core-switch-01" || s.PollID != "poll-1" || s.Timestamp != 1000 {
			t.Fatalf("sample %+v has unexpected device/poll/timestamp", s)
		}
		if s.Labels["site"] != "dc01" {
			t.Fatalf("sample %+v lost the device label", s)
		}
		if s.Labels[targetLabel] != "192.0.2.1" {
			t.Fatalf("sample %+v missing target label", s)
		}
	}

	status := byName["ping_status"]
	if len(status) != 1 || status[0].Value != 1 || status[0].Type != sample.MetricGauge {
		t.Fatalf("ping_status = %#v, want one gauge sample with value 1", status)
	}

	loss := byName["ping_loss_percent"]
	if len(loss) != 1 || loss[0].Value != 20 || loss[0].Type != sample.MetricGauge {
		t.Fatalf("ping_loss_percent = %#v, want one gauge sample with value 20", loss)
	}

	sentCount := byName["ping_rtt_snt_count"]
	if len(sentCount) != 1 || sentCount[0].Value != 100 || sentCount[0].Type != sample.MetricCounter {
		t.Fatalf("ping_rtt_snt_count = %#v, want counter with cumulative value 100", sentCount)
	}
	sentFail := byName["ping_rtt_snt_fail_count"]
	if len(sentFail) != 1 || sentFail[0].Value != 3 || sentFail[0].Type != sample.MetricCounter {
		t.Fatalf("ping_rtt_snt_fail_count = %#v, want counter with cumulative value 3", sentFail)
	}
	sentSeconds := byName["ping_rtt_snt_seconds"]
	if len(sentSeconds) != 1 || sentSeconds[0].Value != 1.5 || sentSeconds[0].Type != sample.MetricCounter {
		t.Fatalf("ping_rtt_snt_seconds = %#v, want counter with cumulative value 1.5", sentSeconds)
	}

	rtt := byName["ping_rtt_seconds"]
	if len(rtt) != 8 {
		t.Fatalf("ping_rtt_seconds sample count = %d, want 8 (best/worst/mean/sum/sd/usd/csd/range)", len(rtt))
	}
	byType := map[string]sample.Sample{}
	for _, s := range rtt {
		if s.Type != sample.MetricGauge {
			t.Fatalf("ping_rtt_seconds{type=%s} type = %s, want gauge", s.Labels[typeLabel], s.Type)
		}
		byType[s.Labels[typeLabel]] = s
	}
	wantValues := map[string]float64{
		"best": 0.01, "worst": 0.03, "mean": 0.02, "sum": 0.08,
		"sd": 1e-4, "usd": 0.01, "csd": 0.012, "range": 0.02,
	}
	for bucket, want := range wantValues {
		got, ok := byType[bucket]
		if !ok {
			t.Fatalf("ping_rtt_seconds missing type=%s", bucket)
		}
		if got.Value != want {
			t.Fatalf("ping_rtt_seconds{type=%s} = %v, want %v", bucket, got.Value, want)
		}
	}
}

func TestBuildSamplesMetricPrefix(t *testing.T) {
	result := Result{Target: "192.0.2.1", Sent: 1, Received: 1}
	samples := BuildSamples(result, CounterTotals{}, "snmpcollector_", "device", "poll", nil, 1)
	for _, s := range samples {
		if len(s.Name) < len("snmpcollector_ping_") || s.Name[:len("snmpcollector_ping_")] != "snmpcollector_ping_" {
			t.Fatalf("sample name %q does not carry the configured prefix", s.Name)
		}
	}
}

func TestBuildSamplesDoesNotMutateInputLabels(t *testing.T) {
	labels := map[string]string{"site": "dc01"}
	_ = BuildSamples(Result{Target: "192.0.2.1"}, CounterTotals{}, "", "device", "poll", labels, 1)
	if len(labels) != 1 || labels["site"] != "dc01" {
		t.Fatalf("BuildSamples mutated the caller's label map: %#v", labels)
	}
}
