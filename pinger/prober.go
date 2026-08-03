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
	"fmt"
	"math/rand/v2"
	"net"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

// ICMP protocol numbers used by icmp.ParseMessage. golang.org/x/net/icmp
// keeps its iana package internal, so callers use the raw numbers directly,
// same as the package's own examples.
const (
	protocolICMP     = 1
	protocolIPv6ICMP = 58

	// MaxProbeCount and MaxPayloadSize are hard safety limits. Operators can
	// configure a lower per-cycle count in the scheduler, but callers cannot
	// bypass these bounds by invoking ICMPProber directly.
	MaxProbeCount  = 1024
	MaxPayloadSize = 65507
)

// Result is the output-independent result of one ICMP probe cycle against a
// single target (mục 11.6).
type Result struct {
	Target      string
	Sent        int
	Received    int
	Stats       RTTStats
	LossPercent float64
	StartedAt   time.Time
	EndedAt     time.Time
}

// Prober sends ICMP echo requests and measures round-trip time.
type Prober interface {
	Probe(ctx context.Context, target string, count int, timeout time.Duration, payloadSize int) (Result, error)
}

// TargetChecker validates DNS resolution and socket capability before a
// scheduler activates a new inventory snapshot.
type TargetChecker interface {
	CheckTargets(context.Context, []string) error
}

// ICMPProber implements Prober using golang.org/x/net/icmp. By default it
// uses unprivileged datagram-oriented ICMP sockets (no CAP_NET_RAW
// required; Linux needs net.ipv4.ping_group_range to permit the process
// group). Setting Privileged uses raw ICMP sockets instead, which require
// CAP_NET_RAW (mục 11.5).
type ICMPProber struct {
	Privileged bool

	// resolveIP and listen are overridable for tests that cannot open real
	// ICMP sockets in a sandboxed environment. listen returns net.PacketConn
	// (which *icmp.PacketConn satisfies) rather than the concrete type so
	// tests can inject an in-memory fake.
	resolveIP func(ctx context.Context, target string) (net.IP, error)
	listen    func(network, address string) (net.PacketConn, error)
}

// NewICMPProber constructs a Prober backed by real ICMP sockets.
func NewICMPProber(privileged bool) *ICMPProber {
	return &ICMPProber{
		Privileged: privileged,
		resolveIP:  resolveIP,
		listen: func(network, address string) (net.PacketConn, error) {
			return icmp.ListenPacket(network, address)
		},
	}
}

func (p *ICMPProber) resolve() func(context.Context, string) (net.IP, error) {
	if p.resolveIP != nil {
		return p.resolveIP
	}
	return resolveIP
}

func (p *ICMPProber) listenFn() func(string, string) (net.PacketConn, error) {
	if p.listen != nil {
		return p.listen
	}
	return func(network, address string) (net.PacketConn, error) {
		return icmp.ListenPacket(network, address)
	}
}

// CheckTargets resolves every distinct target and verifies that the process
// can open the required IPv4/IPv6 ICMP socket type. One socket per address
// family is sufficient because Probe opens the same kind of socket later.
func (p *ICMPProber) CheckTargets(ctx context.Context, targets []string) error {
	if ctx == nil {
		return fmt.Errorf("ping target check context is required")
	}

	seen := make(map[string]struct{}, len(targets))
	families := make(map[bool]struct{}, 2)
	for _, target := range targets {
		if _, exists := seen[target]; exists {
			continue
		}
		seen[target] = struct{}{}
		if err := ctx.Err(); err != nil {
			return err
		}
		ip, err := p.resolve()(ctx, target)
		if err != nil {
			return fmt.Errorf("resolve ping target %q: %w", target, err)
		}
		if ip == nil {
			return fmt.Errorf("resolve ping target %q: resolver returned no address", target)
		}
		families[ip.To4() != nil] = struct{}{}
	}

	for _, isIPv4 := range []bool{true, false} {
		if _, needed := families[isIPv4]; !needed {
			continue
		}
		params := icmpParamsFor(isIPv4, p.Privileged)
		conn, err := p.listenFn()(params.network, params.bindAddress)
		if err != nil {
			return fmt.Errorf("open ICMP socket (network=%s, privileged=%v): %w", params.network, p.Privileged, err)
		}
		if conn == nil {
			return fmt.Errorf("open ICMP socket (network=%s, privileged=%v): listener returned no connection", params.network, p.Privileged)
		}
		if err := conn.Close(); err != nil {
			return fmt.Errorf("close ICMP capability-check socket (network=%s): %w", params.network, err)
		}
	}
	return nil
}

// Probe sends count ICMP echo requests back-to-back, then collects matching
// replies for at most timeout. This bounds a full-loss cycle near one timeout
// instead of count*timeout while preserving per-sequence RTT measurements.
func (p *ICMPProber) Probe(ctx context.Context, target string, count int, timeout time.Duration, payloadSize int) (result Result, err error) {
	result = Result{Target: target, StartedAt: time.Now()}
	var rtts []float64
	defer func() {
		result.EndedAt = time.Now()
		result.Stats = computeRTTStats(rtts)
		result.LossPercent = lossPercent(result.Sent, result.Received)
	}()

	if ctx == nil {
		return result, fmt.Errorf("ping context is required")
	}
	if count <= 0 {
		return result, fmt.Errorf("ping count must be positive")
	}
	if count > MaxProbeCount {
		return result, fmt.Errorf("ping count %d exceeds hard maximum %d", count, MaxProbeCount)
	}
	if timeout <= 0 {
		return result, fmt.Errorf("ping timeout must be positive")
	}
	if payloadSize <= 0 {
		return result, fmt.Errorf("ping payload size must be positive")
	}
	if payloadSize > MaxPayloadSize {
		return result, fmt.Errorf("ping payload size %d exceeds maximum %d", payloadSize, MaxPayloadSize)
	}

	ip, err := p.resolve()(ctx, target)
	if err != nil {
		return result, fmt.Errorf("resolve ping target %q: %w", target, err)
	}
	if ip == nil {
		return result, fmt.Errorf("resolve ping target %q: resolver returned no address", target)
	}
	isIPv4 := ip.To4() != nil

	params := icmpParamsFor(isIPv4, p.Privileged)
	conn, err := p.listenFn()(params.network, params.bindAddress)
	if err != nil {
		return result, fmt.Errorf("open ICMP socket (network=%s, privileged=%v): %w", params.network, p.Privileged, err)
	}
	defer conn.Close()
	stopCancellation := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	defer stopCancellation()

	dst := params.destination(ip)
	id := int(rand.Uint32() & 0xffff)
	payload := make([]byte, payloadSize)
	for i := range payload {
		payload[i] = byte(i)
	}

	deadline := boundedDeadline(ctx, time.Now().Add(timeout))
	if err := conn.SetDeadline(deadline); err != nil {
		return result, fmt.Errorf("set ICMP deadline: %w", err)
	}

	sentAt := make(map[int]time.Time, count)
	for seq := 1; seq <= count; seq++ {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		wireBytes, err := marshalEchoRequest(params, id, seq, payload)
		if err != nil {
			return result, err
		}
		started := time.Now()
		if _, err := conn.WriteTo(wireBytes, dst); err != nil {
			return result, fmt.Errorf("send ICMP echo request: %w", err)
		}
		result.Sent++
		sentAt[seq] = started
	}

	// Give the final packet a complete timeout window. The requests above are
	// emitted back-to-back, so this adds only send-loop overhead for earlier
	// packets and keeps the cycle bounded independently of count.
	deadline = boundedDeadline(ctx, time.Now().Add(timeout))
	if err := conn.SetDeadline(deadline); err != nil {
		return result, fmt.Errorf("set ICMP reply deadline: %w", err)
	}

	rtts = make([]float64, 0, count)
	replyBuffer := make([]byte, max(1500, payloadSize+8))
	for len(sentAt) > 0 {
		n, peer, readErr := conn.ReadFrom(replyBuffer)
		if readErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return result, ctxErr
			}
			var netErr net.Error
			if errors.As(readErr, &netErr) && netErr.Timeout() {
				break
			}
			return result, fmt.Errorf("receive ICMP echo reply: %w", readErr)
		}
		if !addrMatches(peer, dst) {
			continue
		}
		reply, parseErr := icmp.ParseMessage(params.protocolNumber, replyBuffer[:n])
		if parseErr != nil || reply.Type != params.replyType {
			continue
		}
		echo, ok := reply.Body.(*icmp.Echo)
		if !ok {
			continue
		}
		started, awaiting := sentAt[echo.Seq]
		if !awaiting {
			continue
		}
		// The kernel rewrites the ID on unprivileged datagram sockets. Raw
		// sockets receive system-wide traffic and still require an ID match.
		if params.privileged && echo.ID != id {
			continue
		}
		delete(sentAt, echo.Seq)
		result.Received++
		rtts = append(rtts, time.Since(started).Seconds())
	}

	return result, nil
}

func marshalEchoRequest(params icmpParams, id, seq int, payload []byte) ([]byte, error) {
	message := icmp.Message{
		Type: params.echoType,
		Code: 0,
		Body: &icmp.Echo{ID: id, Seq: seq, Data: payload},
	}
	wireBytes, err := message.Marshal(nil)
	if err != nil {
		return nil, fmt.Errorf("marshal ICMP echo request: %w", err)
	}
	return wireBytes, nil
}

func boundedDeadline(ctx context.Context, fallback time.Time) time.Time {
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(fallback) {
		return deadline
	}
	return fallback
}

func addrMatches(peer, dst net.Addr) bool {
	peerIP, dstIP := addrIP(peer), addrIP(dst)
	if peerIP == nil || dstIP == nil {
		return true
	}
	return peerIP.Equal(dstIP)
}

func addrIP(addr net.Addr) net.IP {
	switch a := addr.(type) {
	case *net.UDPAddr:
		return a.IP
	case *net.IPAddr:
		return a.IP
	default:
		return nil
	}
}

type icmpParams struct {
	network        string
	bindAddress    string
	protocolNumber int
	echoType       icmp.Type
	replyType      icmp.Type
	privileged     bool
}

func (p icmpParams) destination(ip net.IP) net.Addr {
	if p.privileged {
		return &net.IPAddr{IP: ip}
	}
	return &net.UDPAddr{IP: ip}
}

func icmpParamsFor(isIPv4, privileged bool) icmpParams {
	switch {
	case isIPv4 && !privileged:
		return icmpParams{network: "udp4", bindAddress: "0.0.0.0", protocolNumber: protocolICMP, echoType: ipv4.ICMPTypeEcho, replyType: ipv4.ICMPTypeEchoReply}
	case isIPv4 && privileged:
		return icmpParams{network: "ip4:icmp", bindAddress: "0.0.0.0", protocolNumber: protocolICMP, echoType: ipv4.ICMPTypeEcho, replyType: ipv4.ICMPTypeEchoReply, privileged: true}
	case !isIPv4 && !privileged:
		return icmpParams{network: "udp6", bindAddress: "::", protocolNumber: protocolIPv6ICMP, echoType: ipv6.ICMPTypeEchoRequest, replyType: ipv6.ICMPTypeEchoReply}
	default:
		return icmpParams{network: "ip6:ipv6-icmp", bindAddress: "::", protocolNumber: protocolIPv6ICMP, echoType: ipv6.ICMPTypeEchoRequest, replyType: ipv6.ICMPTypeEchoReply, privileged: true}
	}
}

func resolveIP(ctx context.Context, target string) (net.IP, error) {
	if ip := net.ParseIP(target); ip != nil {
		return ip, nil
	}
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", target)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("no addresses found for %q", target)
	}
	return ips[0], nil
}
