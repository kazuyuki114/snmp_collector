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
	"math"
	"testing"
)

func TestComputeRTTStatsEmpty(t *testing.T) {
	stats := computeRTTStats(nil)
	if stats != (RTTStats{}) {
		t.Fatalf("computeRTTStats(nil) = %#v, want zero value", stats)
	}
}

func TestComputeRTTStatsSingleSample(t *testing.T) {
	stats := computeRTTStats([]float64{0.01})
	if stats.Best != 0.01 || stats.Worst != 0.01 || stats.Mean != 0.01 || stats.Sum != 0.01 {
		t.Fatalf("single-sample stats = %#v, want best=worst=mean=sum=0.01", stats)
	}
	if stats.Range != 0 {
		t.Fatalf("single-sample Range = %v, want 0", stats.Range)
	}
	if stats.SD != 0 || stats.USD != 0 {
		t.Fatalf("single-sample SD/USD = %v/%v, want 0/0", stats.SD, stats.USD)
	}
	if stats.CSD != 0 {
		t.Fatalf("single-sample CSD = %v, want 0 (n-1 = 0 is undefined)", stats.CSD)
	}
}

func TestComputeRTTStatsKnownValues(t *testing.T) {
	// RTTs in seconds: 10ms, 20ms, 30ms.
	rtts := []float64{0.010, 0.020, 0.030}
	stats := computeRTTStats(rtts)

	wantBest, wantWorst, wantMean, wantSum := 0.010, 0.030, 0.020, 0.060
	if !almostEqual(stats.Best, wantBest) {
		t.Errorf("Best = %v, want %v", stats.Best, wantBest)
	}
	if !almostEqual(stats.Worst, wantWorst) {
		t.Errorf("Worst = %v, want %v", stats.Worst, wantWorst)
	}
	if !almostEqual(stats.Mean, wantMean) {
		t.Errorf("Mean = %v, want %v", stats.Mean, wantMean)
	}
	if !almostEqual(stats.Sum, wantSum) {
		t.Errorf("Sum = %v, want %v", stats.Sum, wantSum)
	}
	wantRange := 0.020
	if !almostEqual(stats.Range, wantRange) {
		t.Errorf("Range = %v, want %v", stats.Range, wantRange)
	}

	// Deviations from mean (0.02): -0.01, 0, 0.01. Squared: 1e-4, 0, 1e-4.
	wantSD := (1e-4 + 0 + 1e-4) / 3
	if !almostEqual(stats.SD, wantSD) {
		t.Errorf("SD = %v, want %v", stats.SD, wantSD)
	}
	wantUSD := math.Sqrt(wantSD)
	if !almostEqual(stats.USD, wantUSD) {
		t.Errorf("USD = %v, want %v", stats.USD, wantUSD)
	}
	wantCSD := math.Sqrt((1e-4 + 0 + 1e-4) / 2)
	if !almostEqual(stats.CSD, wantCSD) {
		t.Errorf("CSD = %v, want %v", stats.CSD, wantCSD)
	}
}

func TestLossPercent(t *testing.T) {
	tests := []struct {
		sent, received int
		want           float64
	}{
		{sent: 5, received: 5, want: 0},
		{sent: 5, received: 0, want: 100},
		{sent: 5, received: 4, want: 20},
		{sent: 0, received: 0, want: 0},
	}
	for _, tt := range tests {
		got := lossPercent(tt.sent, tt.received)
		if !almostEqual(got, tt.want) {
			t.Errorf("lossPercent(%d, %d) = %v, want %v", tt.sent, tt.received, got, tt.want)
		}
	}
}

func almostEqual(a, b float64) bool {
	const epsilon = 1e-9
	return math.Abs(a-b) < epsilon
}
