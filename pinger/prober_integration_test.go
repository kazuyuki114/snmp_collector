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
	"context"
	"testing"
	"time"

	"golang.org/x/net/icmp"
)

// TestICMPProberProbeLoopbackRealSocket exercises NewICMPProber end to end
// against a real unprivileged ICMP socket. Sandboxed environments and
// kernels without net.ipv4.ping_group_range configured cannot open one, so
// the test skips instead of failing (mục 11.5 requires a clear failure, not
// a silent fallback, but that behavior belongs to the collector's startup
// logging, not this test).
func TestICMPProberProbeLoopbackRealSocket(t *testing.T) {
	probe, err := icmp.ListenPacket("udp4", "127.0.0.1")
	if err != nil {
		t.Skipf("unprivileged ICMP is not available in this environment: %v", err)
	}
	_ = probe.Close()

	prober := NewICMPProber(false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result, err := prober.Probe(ctx, "127.0.0.1", 3, time.Second, 32)
	if err != nil {
		t.Fatalf("Probe(127.0.0.1) returned unexpected error: %v", err)
	}
	if result.Received == 0 {
		t.Fatalf("Probe(127.0.0.1) received 0 of %d packets, want at least one loopback reply", result.Sent)
	}
}
