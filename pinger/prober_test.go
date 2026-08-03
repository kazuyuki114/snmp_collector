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
	"errors"
	"net"
	"testing"
	"time"

	"golang.org/x/net/icmp"
)

// fakePacketConn simulates an ICMP socket in memory so tests do not require
// CAP_NET_RAW or a kernel with net.ipv4.ping_group_range configured.
//
// It also reproduces a real kernel quirk that a naive fake previously
// masked: on Linux, unprivileged (udp4/udp6) ICMP sockets are demultiplexed
// by the kernel, which rewrites the outgoing Echo ID to its own identifier
// (observed in practice as the ephemeral port) rather than passing through
// the ID the application set. Replies therefore never carry back the ID
// Probe sent — matching on ID for unprivileged sockets is what
// caused every real packet to look "lost". kernelAssignedID simulates that
// rewrite so the fake fails the same way the real kernel would if the
// production code regresses to checking ID unconditionally.
type fakePacketConn struct {
	params           icmpParams
	peer             net.Addr
	lossSeqs         map[int]bool
	garbage          bool // if true, send one non-matching reply before the real one
	kernelAssignedID int  // reply ID used when params.privileged is false

	reply    chan []byte
	deadline time.Time
	closed   bool
}

func newFakePacketConn(params icmpParams, peer net.Addr) *fakePacketConn {
	return &fakePacketConn{params: params, peer: peer, lossSeqs: map[int]bool{}, kernelAssignedID: 999, reply: make(chan []byte, MaxProbeCount*2)}
}

func (c *fakePacketConn) WriteTo(b []byte, _ net.Addr) (int, error) {
	msg, err := icmp.ParseMessage(c.params.protocolNumber, b)
	if err != nil {
		return 0, err
	}
	echo, ok := msg.Body.(*icmp.Echo)
	if !ok {
		return 0, errors.New("fakePacketConn: unexpected ICMP body")
	}
	if c.lossSeqs[echo.Seq] {
		return len(b), nil
	}
	replyID := echo.ID
	if !c.params.privileged {
		replyID = c.kernelAssignedID
	}
	if c.garbage {
		wrong := icmp.Message{Type: c.params.replyType, Code: 0, Body: &icmp.Echo{ID: replyID + 1, Seq: echo.Seq, Data: echo.Data}}
		wb, marshalErr := wrong.Marshal(nil)
		if marshalErr != nil {
			return 0, marshalErr
		}
		c.reply <- wb
	}
	reply := icmp.Message{Type: c.params.replyType, Code: 0, Body: &icmp.Echo{ID: replyID, Seq: echo.Seq, Data: echo.Data}}
	wb, err := reply.Marshal(nil)
	if err != nil {
		return 0, err
	}
	c.reply <- wb
	return len(b), nil
}

func (c *fakePacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	var remaining time.Duration
	if !c.deadline.IsZero() {
		remaining = time.Until(c.deadline)
		if remaining <= 0 {
			return 0, nil, errTimeout{}
		}
	} else {
		remaining = time.Second
	}
	select {
	case data := <-c.reply:
		n := copy(b, data)
		return n, c.peer, nil
	case <-time.After(remaining):
		return 0, nil, errTimeout{}
	}
}

func (c *fakePacketConn) Close() error                      { c.closed = true; return nil }
func (c *fakePacketConn) LocalAddr() net.Addr               { return c.peer }
func (c *fakePacketConn) SetDeadline(t time.Time) error     { c.deadline = t; return nil }
func (c *fakePacketConn) SetReadDeadline(t time.Time) error { c.deadline = t; return nil }
func (c *fakePacketConn) SetWriteDeadline(time.Time) error  { return nil }

type errTimeout struct{}

func (errTimeout) Error() string   { return "i/o timeout" }
func (errTimeout) Timeout() bool   { return true }
func (errTimeout) Temporary() bool { return true }

func newTestProber(conn net.PacketConn, connErr error, ip net.IP, resolveErr error) *ICMPProber {
	return &ICMPProber{
		resolveIP: func(context.Context, string) (net.IP, error) { return ip, resolveErr },
		listen:    func(string, string) (net.PacketConn, error) { return conn, connErr },
	}
}

func TestICMPProberProbeAllReceived(t *testing.T) {
	ip := net.ParseIP("192.0.2.1")
	params := icmpParamsFor(true, false)
	conn := newFakePacketConn(params, params.destination(ip))
	prober := newTestProber(conn, nil, ip, nil)

	result, err := prober.Probe(context.Background(), "target.example", 5, time.Second, 32)
	if err != nil {
		t.Fatalf("Probe() returned unexpected error: %v", err)
	}
	if result.Sent != 5 || result.Received != 5 {
		t.Fatalf("Probe() sent/received = %d/%d, want 5/5", result.Sent, result.Received)
	}
	if result.LossPercent != 0 {
		t.Fatalf("Probe() LossPercent = %v, want 0", result.LossPercent)
	}
	if result.Target != "target.example" {
		t.Fatalf("Probe() Target = %q, want %q", result.Target, "target.example")
	}
	if result.StartedAt.IsZero() || result.EndedAt.IsZero() || result.EndedAt.Before(result.StartedAt) {
		t.Fatalf("Probe() timing = %s..%s, want a complete ordered interval", result.StartedAt, result.EndedAt)
	}
	if !conn.closed {
		t.Fatal("Probe() did not close the ICMP socket")
	}
}

func TestICMPProberProbePartialLoss(t *testing.T) {
	ip := net.ParseIP("192.0.2.1")
	params := icmpParamsFor(true, false)
	conn := newFakePacketConn(params, params.destination(ip))
	conn.lossSeqs[2] = true
	conn.lossSeqs[4] = true
	prober := newTestProber(conn, nil, ip, nil)

	result, err := prober.Probe(context.Background(), "target.example", 5, 100*time.Millisecond, 32)
	if err != nil {
		t.Fatalf("Probe() returned unexpected error: %v", err)
	}
	if result.Sent != 5 || result.Received != 3 {
		t.Fatalf("Probe() sent/received = %d/%d, want 5/3", result.Sent, result.Received)
	}
	if !almostEqual(result.LossPercent, 40) {
		t.Fatalf("Probe() LossPercent = %v, want 40", result.LossPercent)
	}
}

func TestICMPProberProbeFullLossUsesOneTimeoutWindow(t *testing.T) {
	ip := net.ParseIP("192.0.2.1")
	params := icmpParamsFor(true, false)
	conn := newFakePacketConn(params, params.destination(ip))
	for seq := 1; seq <= 5; seq++ {
		conn.lossSeqs[seq] = true
	}
	prober := newTestProber(conn, nil, ip, nil)

	started := time.Now()
	result, err := prober.Probe(context.Background(), "target.example", 5, 50*time.Millisecond, 32)
	if err != nil {
		t.Fatalf("Probe() returned unexpected error: %v", err)
	}
	if result.Sent != 5 || result.Received != 0 || result.LossPercent != 100 {
		t.Fatalf("Probe() full-loss result = sent:%d received:%d loss:%v", result.Sent, result.Received, result.LossPercent)
	}
	if elapsed := time.Since(started); elapsed >= 150*time.Millisecond {
		t.Fatalf("Probe() full-loss cycle took %s, want one timeout window rather than count*timeout", elapsed)
	}
}

// A privileged (raw) socket receives every ICMP echo reply on the host, so
// production code must still filter by ID there; unprivileged sockets are
// already demultiplexed by the kernel (see fakePacketConn's doc comment)
// and have no such garbage-reply scenario to guard against.
func TestICMPProberProbePrivilegedIgnoresMismatchedReply(t *testing.T) {
	ip := net.ParseIP("192.0.2.1")
	params := icmpParamsFor(true, true)
	conn := newFakePacketConn(params, params.destination(ip))
	conn.garbage = true
	prober := newTestProber(conn, nil, ip, nil)
	prober.Privileged = true

	result, err := prober.Probe(context.Background(), "target.example", 1, time.Second, 32)
	if err != nil {
		t.Fatalf("Probe() returned unexpected error: %v", err)
	}
	if result.Received != 1 {
		t.Fatalf("Probe() Received = %d, want 1 (mismatched-ID reply must be skipped, not counted)", result.Received)
	}
}

// TestICMPProberProbeUnprivilegedAcceptsKernelRewrittenID is a regression
// test for the bug found by manually probing 127.0.0.1: Probe used
// to reject every real reply on unprivileged sockets because it demanded
// the ID the process sent, but Linux rewrites that ID before the reply
// comes back. Every packet looked lost even though the kernel replied in
// well under a millisecond.
func TestICMPProberProbeUnprivilegedAcceptsKernelRewrittenID(t *testing.T) {
	ip := net.ParseIP("192.0.2.1")
	params := icmpParamsFor(true, false)
	conn := newFakePacketConn(params, params.destination(ip))
	conn.kernelAssignedID = 999 // deliberately different from whatever Probe() sends
	prober := newTestProber(conn, nil, ip, nil)

	result, err := prober.Probe(context.Background(), "target.example", 3, time.Second, 32)
	if err != nil {
		t.Fatalf("Probe() returned unexpected error: %v", err)
	}
	if result.Received != 3 {
		t.Fatalf("Probe() Received = %d, want 3 (kernel-rewritten ID on an unprivileged socket must still count as a reply)", result.Received)
	}
}

func TestICMPProberProbeSocketOpenFailure(t *testing.T) {
	prober := newTestProber(nil, errors.New("permission denied"), net.ParseIP("192.0.2.1"), nil)
	if _, err := prober.Probe(context.Background(), "target.example", 1, time.Second, 32); err == nil {
		t.Fatal("Probe() with a failing listen func returned nil error")
	}
}

func TestICMPProberProbeResolveFailure(t *testing.T) {
	prober := newTestProber(nil, nil, nil, errors.New("no such host"))
	if _, err := prober.Probe(context.Background(), "target.invalid", 1, time.Second, 32); err == nil {
		t.Fatal("Probe() with a failing resolver returned nil error")
	}
}

func TestICMPProberProbeInvalidArguments(t *testing.T) {
	prober := newTestProber(nil, nil, net.ParseIP("192.0.2.1"), nil)
	if _, err := prober.Probe(context.Background(), "t", 0, time.Second, 32); err == nil {
		t.Fatal("Probe() with count=0 returned nil error")
	}
	if _, err := prober.Probe(context.Background(), "t", 1, 0, 32); err == nil {
		t.Fatal("Probe() with timeout=0 returned nil error")
	}
	if _, err := prober.Probe(context.Background(), "t", MaxProbeCount+1, time.Second, 32); err == nil {
		t.Fatal("Probe() above the hard count maximum returned nil error")
	}
	if _, err := prober.Probe(context.Background(), "t", 1, time.Second, 0); err == nil {
		t.Fatal("Probe() with payloadSize=0 returned nil error")
	}
	if _, err := prober.Probe(context.Background(), "t", 1, time.Second, MaxPayloadSize+1); err == nil {
		t.Fatal("Probe() above the payload maximum returned nil error")
	}
}

func TestICMPProberCheckTargetsResolvesAndChecksEachFamilyOnce(t *testing.T) {
	var networks []string
	prober := &ICMPProber{
		resolveIP: func(_ context.Context, target string) (net.IP, error) {
			if target == "v6.example" {
				return net.ParseIP("2001:db8::1"), nil
			}
			return net.ParseIP("192.0.2.1"), nil
		},
		listen: func(network, _ string) (net.PacketConn, error) {
			networks = append(networks, network)
			params := icmpParamsFor(network == "udp4", false)
			return newFakePacketConn(params, params.destination(net.ParseIP("192.0.2.1"))), nil
		},
	}
	if err := prober.CheckTargets(context.Background(), []string{"v4.example", "v4.example", "v6.example"}); err != nil {
		t.Fatalf("CheckTargets() returned unexpected error: %v", err)
	}
	if len(networks) != 2 || networks[0] != "udp4" || networks[1] != "udp6" {
		t.Fatalf("checked networks = %v, want [udp4 udp6]", networks)
	}
}

func TestICMPProberCheckTargetsRejectsResolutionAndSocketFailures(t *testing.T) {
	resolveFailure := newTestProber(nil, nil, nil, errors.New("no such host"))
	if err := resolveFailure.CheckTargets(context.Background(), []string{"bad.example"}); err == nil {
		t.Fatal("CheckTargets() accepted an unresolvable target")
	}

	socketFailure := newTestProber(nil, errors.New("operation not permitted"), net.ParseIP("192.0.2.1"), nil)
	if err := socketFailure.CheckTargets(context.Background(), []string{"target.example"}); err == nil {
		t.Fatal("CheckTargets() accepted an unavailable ICMP socket")
	}
}

func TestICMPParamsForSelectsCorrectFamily(t *testing.T) {
	tests := []struct {
		name       string
		isIPv4     bool
		privileged bool
		wantNet    string
	}{
		{"ipv4 unprivileged", true, false, "udp4"},
		{"ipv4 privileged", true, true, "ip4:icmp"},
		{"ipv6 unprivileged", false, false, "udp6"},
		{"ipv6 privileged", false, true, "ip6:ipv6-icmp"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := icmpParamsFor(tt.isIPv4, tt.privileged)
			if got.network != tt.wantNet {
				t.Fatalf("network = %q, want %q", got.network, tt.wantNet)
			}
			if got.privileged != tt.privileged {
				t.Fatalf("privileged = %v, want %v", got.privileged, tt.privileged)
			}
		})
	}
}

func TestICMPParamsDestinationAddrType(t *testing.T) {
	ip := net.ParseIP("192.0.2.1")
	unprivileged := icmpParamsFor(true, false).destination(ip)
	if _, ok := unprivileged.(*net.UDPAddr); !ok {
		t.Fatalf("unprivileged destination = %T, want *net.UDPAddr", unprivileged)
	}
	privileged := icmpParamsFor(true, true).destination(ip)
	if _, ok := privileged.(*net.IPAddr); !ok {
		t.Fatalf("privileged destination = %T, want *net.IPAddr", privileged)
	}
}
