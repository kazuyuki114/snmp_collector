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

import "math"

// RTTStats holds the round-trip-time statistics network_exporter exposes as
// ping_rtt_seconds{type=...} for one probe cycle. All fields are seconds.
type RTTStats struct {
	Best  float64
	Worst float64
	Mean  float64
	Sum   float64
	SD    float64 // Squared deviation (population variance).
	USD   float64 // Uncorrected standard deviation (divides by n).
	CSD   float64 // Corrected standard deviation, Bessel's (divides by n-1).
	Range float64 // Worst - Best.
}

// computeRTTStats derives RTTStats from the round-trip time of every
// received packet in one probe cycle. An empty slice (100% loss) returns the
// zero value.
func computeRTTStats(rtts []float64) RTTStats {
	n := len(rtts)
	if n == 0 {
		return RTTStats{}
	}

	stats := RTTStats{Best: rtts[0], Worst: rtts[0]}
	for _, v := range rtts {
		if v < stats.Best {
			stats.Best = v
		}
		if v > stats.Worst {
			stats.Worst = v
		}
		stats.Sum += v
	}
	stats.Mean = stats.Sum / float64(n)
	stats.Range = stats.Worst - stats.Best

	var sumSquaredDeviation float64
	for _, v := range rtts {
		deviation := v - stats.Mean
		sumSquaredDeviation += deviation * deviation
	}
	stats.SD = sumSquaredDeviation / float64(n)
	stats.USD = math.Sqrt(stats.SD)
	if n > 1 {
		stats.CSD = math.Sqrt(sumSquaredDeviation / float64(n-1))
	}
	return stats
}

// lossPercent computes the percentage of packets that did not receive an
// echo reply within the per-packet timeout.
func lossPercent(sent, received int) float64 {
	if sent <= 0 {
		return 0
	}
	return float64(sent-received) / float64(sent) * 100
}
