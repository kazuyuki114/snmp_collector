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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/promslog"

	snmpconfig "github.com/prometheus/snmp_exporter/config"
	"github.com/prometheus/snmp_exporter/inventory"
	"github.com/prometheus/snmp_exporter/sample"
)

type fakeClock struct {
	mu          sync.Mutex
	now         time.Time
	timers      []*fakeTimer
	resetEvents chan struct{}
}

type fakeTimer struct {
	clock    *fakeClock
	channel  chan time.Time
	deadline time.Time
	active   bool
}

const testWaitTimeout = 5 * time.Second

func newFakeClock(now time.Time) *fakeClock {
	return &fakeClock{now: now, resetEvents: make(chan struct{}, 100)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) NewTimer(duration time.Duration) timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	result := &fakeTimer{clock: c, channel: make(chan time.Time, 1)}
	result.resetLocked(duration)
	c.timers = append(c.timers, result)
	return result
}

func (c *fakeClock) Advance(duration time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(duration)
	fired := false
	for _, current := range c.timers {
		if current.active && !current.deadline.After(c.now) {
			current.active = false
			current.channel <- c.now
			fired = true
		}
	}
	return fired
}

func (c *fakeClock) advanceAndWait(t *testing.T, duration time.Duration) {
	t.Helper()
	for {
		select {
		case <-c.resetEvents:
		default:
			goto drained
		}
	}
drained:
	if !c.Advance(duration) {
		t.Fatalf("clock advance by %s did not fire a timer", duration)
	}
	select {
	case <-c.resetEvents:
	case <-time.After(testWaitTimeout):
		t.Fatal("scheduler did not reset its timer after clock advance")
	}
}

func (t *fakeTimer) C() <-chan time.Time { return t.channel }

func (t *fakeTimer) Reset(duration time.Duration) {
	t.clock.mu.Lock()
	t.resetLocked(duration)
	t.clock.mu.Unlock()
	select {
	case t.clock.resetEvents <- struct{}{}:
	default:
	}
}

func (t *fakeTimer) resetLocked(duration time.Duration) {
	t.deadline = t.clock.now.Add(duration)
	t.active = true
	if duration <= 0 {
		t.active = false
		select {
		case t.channel <- t.clock.now:
		default:
		}
	}
}

func (t *fakeTimer) Stop() {
	t.clock.mu.Lock()
	t.active = false
	t.clock.mu.Unlock()
}

type probeResponse struct {
	result Result
	err    error
}

// controlledProber blocks each Probe() call on a response the test supplies,
// so the test controls exactly when a probe cycle completes.
type controlledProber struct {
	started   chan string
	responses chan probeResponse
}

func newControlledProber() *controlledProber {
	return &controlledProber{started: make(chan string, 10), responses: make(chan probeResponse)}
}

func (p *controlledProber) Probe(ctx context.Context, target string, _ int, _ time.Duration, _ int) (Result, error) {
	p.started <- target
	select {
	case response := <-p.responses:
		return response.result, response.err
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
}

// scriptedProber returns a scripted error for the first len(errors) calls and
// succeeds after that, recording each call index on started.
type scriptedProber struct {
	mu      sync.Mutex
	errors  []error
	count   int
	started chan int
}

type checkingProber struct {
	checkErr error
	checked  []string
}

func (p *checkingProber) CheckTargets(_ context.Context, targets []string) error {
	p.checked = append([]string(nil), targets...)
	return p.checkErr
}

func (*checkingProber) Probe(_ context.Context, target string, count int, _ time.Duration, _ int) (Result, error) {
	return Result{Target: target, Sent: count, Received: count}, nil
}

func (p *scriptedProber) Probe(_ context.Context, target string, _ int, _ time.Duration, _ int) (Result, error) {
	p.mu.Lock()
	p.count++
	call := p.count
	var err error
	if call <= len(p.errors) {
		err = p.errors[call-1]
	}
	p.mu.Unlock()
	p.started <- call
	return Result{Target: target, Sent: 1, Received: 1, Stats: RTTStats{Sum: 0.01}}, err
}

type channelSink struct {
	batches chan []sample.Sample
}

func (s *channelSink) Write(ctx context.Context, batch []sample.Sample) error {
	select {
	case s.batches <- batch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func newTestScheduler(t *testing.T, fake *fakeClock, prober Prober, sink Sink, metrics Metrics) *Scheduler {
	t.Helper()
	result, err := New(Config{
		Workers:           2,
		QueueSize:         4,
		DeliveryQueueSize: 2,
		Jitter:            0,
		QueueRetry:        time.Second,
		MaxBackoff:        time.Minute,
		MaxCount:          20,
		PayloadSize:       32,
	}, prober, sink, promslog.NewNopLogger(), metrics)
	if err != nil {
		t.Fatalf("New() returned unexpected error: %v", err)
	}
	result.clock = fake
	result.jitterFn = func(time.Duration) time.Duration { return 0 }
	return result
}

func startTestScheduler(t *testing.T, scheduler *Scheduler) {
	t.Helper()
	if err := scheduler.Start(context.Background()); err != nil {
		t.Fatalf("Start() returned unexpected error: %v", err)
	}
}

func stopTestScheduler(t *testing.T, scheduler *Scheduler) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := scheduler.Stop(ctx); err != nil {
		t.Fatalf("Stop() returned unexpected error: %v", err)
	}
}

// loadPingInventory writes a fixture inventory with one device. pingEnabled
// controls the device's ping.enabled override; empty omits the device
// entirely (used to exercise delete-on-reconcile).
func loadPingInventory(t *testing.T, empty, pingEnabled bool) *inventory.Snapshot {
	t.Helper()
	lines := []string{"devices:"}
	if !empty {
		enabledLine := ""
		if !pingEnabled {
			enabledLine = "      enabled: false\n"
		}
		lines = append(lines,
			"  - id: target-01",
			"    address: udp://192.0.2.9:161",
			"    profile: if_mib",
			"    auth: public_v2",
			"    interval: 1m",
			"    timeout: 5s",
			"    ping:\n"+enabledLine,
		)
	}
	path := filepath.Join(t.TempDir(), "devices.yml")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write inventory fixture: %v", err)
	}
	loader := inventory.NewLoader(time.Minute, 5*time.Second).WithPingDefaults(PingDefaults())
	loaded, err := loader.Load([]string{path}, testProfiles())
	if err != nil {
		t.Fatalf("load inventory fixture: %v", err)
	}
	return loaded
}

// PingDefaults returns the collector-wide ping defaults used by scheduler
// tests: enabled, 10s interval, 1s timeout, 3 packets per cycle.
func PingDefaults() inventory.PingDefaults {
	return inventory.PingDefaults{Enabled: true, Interval: 10 * time.Second, Timeout: time.Second, Count: 3, MaxCount: 20}
}

func waitForCall[T comparable](t *testing.T, calls <-chan T, want T) {
	t.Helper()
	select {
	case got := <-calls:
		if got != want {
			t.Fatalf("probe call = %v, want %v", got, want)
		}
	case <-time.After(testWaitTimeout):
		t.Fatalf("timed out waiting for probe call %v", want)
	}
}

func waitForBatch(t *testing.T, batches <-chan []sample.Sample) []sample.Sample {
	t.Helper()
	select {
	case batch := <-batches:
		return batch
	case <-time.After(testWaitTimeout):
		t.Fatal("timed out waiting for output batch")
		return nil
	}
}

func TestSchedulerProbesPingOnlyDeviceWithoutProfile(t *testing.T) {
	fake := newFakeClock(time.Date(2026, 7, 21, 0, 0, 0, 0, time.UTC))
	prober := newControlledProber()
	sink := &channelSink{batches: make(chan []sample.Sample, 10)}
	scheduler := newTestScheduler(t, fake, prober, sink, Metrics{})
	startTestScheduler(t, scheduler)

	lines := []string{
		"devices:",
		"  - id: iot-sensor-01",
		"    address: udp://192.0.2.60",
	}
	path := filepath.Join(t.TempDir(), "devices.yml")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write inventory fixture: %v", err)
	}
	loader := inventory.NewLoader(time.Minute, 5*time.Second).WithPingDefaults(PingDefaults())
	snapshot, err := loader.Load([]string{path}, testProfiles())
	if err != nil {
		t.Fatalf("load inventory fixture: %v", err)
	}

	if err := scheduler.Reconcile(context.Background(), snapshot); err != nil {
		t.Fatalf("Reconcile() returned unexpected error for a ping-only device: %v", err)
	}
	waitForCall(t, prober.started, "192.0.2.60")
	prober.responses <- probeResponse{result: Result{Target: "192.0.2.60", Sent: 3, Received: 3}}
	waitForBatch(t, sink.batches)
	stopTestScheduler(t, scheduler)
}

func TestSchedulerPreventsOverlapAndReconcilesDelete(t *testing.T) {
	fake := newFakeClock(time.Date(2026, 7, 21, 0, 0, 0, 0, time.UTC))
	prober := newControlledProber()
	sink := &channelSink{batches: make(chan []sample.Sample, 10)}
	scheduler := newTestScheduler(t, fake, prober, sink, Metrics{})
	startTestScheduler(t, scheduler)

	if err := scheduler.Reconcile(context.Background(), loadPingInventory(t, false, true)); err != nil {
		t.Fatalf("Reconcile() returned unexpected error: %v", err)
	}
	waitForCall(t, prober.started, "192.0.2.9")

	fake.advanceAndWait(t, 20*time.Second)
	select {
	case target := <-prober.started:
		t.Fatalf("overlapping probe started for %q", target)
	default:
	}

	prober.responses <- probeResponse{result: Result{Target: "192.0.2.9", Sent: 3, Received: 3}}
	waitForBatch(t, sink.batches)
	fake.advanceAndWait(t, 10*time.Second)
	waitForCall(t, prober.started, "192.0.2.9")

	prober.responses <- probeResponse{result: Result{Target: "192.0.2.9", Sent: 3, Received: 3}}
	waitForBatch(t, sink.batches)
	if err := scheduler.Reconcile(context.Background(), loadPingInventory(t, true, true)); err != nil {
		t.Fatalf("delete Reconcile() returned unexpected error: %v", err)
	}
	fake.Advance(time.Minute)
	select {
	case target := <-prober.started:
		t.Fatalf("probe started for deleted device %q", target)
	default:
	}
	stopTestScheduler(t, scheduler)
}

func TestSchedulerExcludesDisabledPing(t *testing.T) {
	fake := newFakeClock(time.Date(2026, 7, 21, 0, 0, 0, 0, time.UTC))
	prober := newControlledProber()
	sink := &channelSink{batches: make(chan []sample.Sample, 10)}
	registry := prometheus.NewRegistry()
	metrics := NewMetrics(registry)
	scheduler := newTestScheduler(t, fake, prober, sink, metrics)
	startTestScheduler(t, scheduler)

	if err := scheduler.Reconcile(context.Background(), loadPingInventory(t, false, false)); err != nil {
		t.Fatalf("Reconcile() returned unexpected error: %v", err)
	}
	if got := counterValue(t, metrics.Targets); got != 0 {
		t.Fatalf("Targets gauge = %v, want 0 for a ping-disabled device", got)
	}
	fake.Advance(time.Hour)
	select {
	case target := <-prober.started:
		t.Fatalf("probe started for ping-disabled device %q", target)
	default:
	}
	stopTestScheduler(t, scheduler)
}

func TestSchedulerAppliesExponentialBackoff(t *testing.T) {
	fake := newFakeClock(time.Date(2026, 7, 21, 0, 0, 0, 0, time.UTC))
	prober := &scriptedProber{
		errors:  []error{errors.New("first failure"), errors.New("second failure")},
		started: make(chan int, 10),
	}
	registry := prometheus.NewRegistry()
	metrics := NewMetrics(registry)
	sink := &channelSink{batches: make(chan []sample.Sample, 10)}
	scheduler := newTestScheduler(t, fake, prober, sink, metrics)
	startTestScheduler(t, scheduler)

	if err := scheduler.Reconcile(context.Background(), loadPingInventory(t, false, true)); err != nil {
		t.Fatalf("Reconcile() returned unexpected error: %v", err)
	}
	waitForCall(t, prober.started, 1)

	if fake.Advance(9 * time.Second) {
		t.Fatal("probe timer fired before first backoff elapsed")
	}
	fake.advanceAndWait(t, time.Second)
	waitForCall(t, prober.started, 2)
	fake.waitForDeadline(t, fake.Now().Add(20*time.Second))

	if fake.Advance(19 * time.Second) {
		t.Fatal("probe timer fired before exponential backoff elapsed")
	}
	fake.advanceAndWait(t, time.Second)
	waitForCall(t, prober.started, 3)
	stopTestScheduler(t, scheduler)
}

func (c *fakeClock) waitForDeadline(t *testing.T, want time.Time) {
	t.Helper()
	deadline := time.Now().Add(testWaitTimeout)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		matches := len(c.timers) == 1 && c.timers[0].active && c.timers[0].deadline.Equal(want)
		c.mu.Unlock()
		if matches {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("scheduler timer did not reach deadline %v", want)
}

func counterValue(t *testing.T, gauge prometheus.Gauge) float64 {
	t.Helper()
	metric := &dto.Metric{}
	if err := gauge.Write(metric); err != nil {
		t.Fatalf("read gauge: %v", err)
	}
	return metric.GetGauge().GetValue()
}

func TestSchedulerCounterTotalsAccumulateAcrossCycles(t *testing.T) {
	fake := newFakeClock(time.Date(2026, 7, 21, 0, 0, 0, 0, time.UTC))
	prober := &scriptedProber{started: make(chan int, 10)}
	sink := &channelSink{batches: make(chan []sample.Sample, 10)}
	scheduler := newTestScheduler(t, fake, prober, sink, Metrics{})
	startTestScheduler(t, scheduler)

	if err := scheduler.Reconcile(context.Background(), loadPingInventory(t, false, true)); err != nil {
		t.Fatalf("Reconcile() returned unexpected error: %v", err)
	}
	waitForCall(t, prober.started, 1)
	first := sentCountFromBatch(t, waitForBatch(t, sink.batches))

	fake.advanceAndWait(t, 10*time.Second)
	waitForCall(t, prober.started, 2)
	second := sentCountFromBatch(t, waitForBatch(t, sink.batches))

	if second <= first {
		t.Fatalf("ping_rtt_snt_count did not accumulate: first=%v second=%v", first, second)
	}
	stopTestScheduler(t, scheduler)
}

func TestSchedulerRejectsUnavailableTargetsBeforeActivation(t *testing.T) {
	fake := newFakeClock(time.Date(2026, 7, 21, 0, 0, 0, 0, time.UTC))
	probeErr := errors.New("ICMP socket unavailable")
	prober := &checkingProber{checkErr: probeErr}
	registry := prometheus.NewRegistry()
	metrics := NewMetrics(registry)
	sink := &channelSink{batches: make(chan []sample.Sample, 10)}
	scheduler := newTestScheduler(t, fake, prober, sink, metrics)
	startTestScheduler(t, scheduler)

	if err := scheduler.Reconcile(context.Background(), loadPingInventory(t, false, true)); !errors.Is(err, probeErr) {
		t.Fatalf("Reconcile() error = %v, want %v", err, probeErr)
	}
	if len(prober.checked) != 1 || prober.checked[0] != "192.0.2.9" {
		t.Fatalf("checked targets = %v, want [192.0.2.9]", prober.checked)
	}
	if got := counterValue(t, metrics.Up); got != 0 {
		t.Fatalf("ping Up = %v after rejected initial inventory, want 0", got)
	}
	if got := counterValue(t, metrics.Targets); got != 0 {
		t.Fatalf("ping Targets = %v after rejected inventory, want 0", got)
	}

	prober.checkErr = nil
	if err := scheduler.Reconcile(context.Background(), loadPingInventory(t, false, true)); err != nil {
		t.Fatalf("Reconcile() after capability recovery returned error: %v", err)
	}
	if got := counterValue(t, metrics.Up); got != 1 {
		t.Fatalf("ping Up = %v after successful activation, want 1", got)
	}
	stopTestScheduler(t, scheduler)
}

func TestSchedulerIgnoresCompletionFromDeletedAndReaddedDevice(t *testing.T) {
	fake := newFakeClock(time.Date(2026, 7, 21, 0, 0, 0, 0, time.UTC))
	sink := &channelSink{batches: make(chan []sample.Sample, 1)}
	scheduler := newTestScheduler(t, fake, newControlledProber(), sink, Metrics{})
	states := make(map[string]*targetState)
	schedule := &targetHeap{}
	var generation uint64

	oldDesired := map[string]*targetState{
		"target-01": {deviceID: "target-01", target: "192.0.2.9", interval: 10 * time.Second, timeout: time.Second, count: 3, heapIndex: -1},
	}
	if err := scheduler.applyReconcile(states, schedule, oldDesired, &generation, fake.Now()); err != nil {
		t.Fatalf("apply old inventory: %v", err)
	}
	oldGeneration := states["target-01"].generation
	states["target-01"].runningGeneration = oldGeneration

	if err := scheduler.applyReconcile(states, schedule, map[string]*targetState{}, &generation, fake.Now()); err != nil {
		t.Fatalf("delete old inventory: %v", err)
	}
	newDesired := map[string]*targetState{
		"target-01": {deviceID: "target-01", target: "198.51.100.9", interval: 10 * time.Second, timeout: time.Second, count: 3, heapIndex: -1},
	}
	if err := scheduler.applyReconcile(states, schedule, newDesired, &generation, fake.Now()); err != nil {
		t.Fatalf("re-add device: %v", err)
	}
	readded := states["target-01"]
	if readded.generation == oldGeneration {
		t.Fatalf("re-added device reused generation %d", oldGeneration)
	}
	readded.runningGeneration = readded.generation

	scheduler.handleCompletion(states, schedule, probeCompletion{
		deviceID:   "target-01",
		generation: oldGeneration,
		finishedAt: fake.Now(),
		result:     Result{Target: "192.0.2.9", Sent: 3, Received: 3},
	})
	if readded.runningGeneration != readded.generation {
		t.Fatalf("stale completion cleared new running generation: got %d want %d", readded.runningGeneration, readded.generation)
	}
	if readded.totals != (CounterTotals{}) {
		t.Fatalf("stale completion changed new counter totals: %#v", readded.totals)
	}
	select {
	case batch := <-sink.batches:
		t.Fatalf("stale completion emitted %d samples", len(batch))
	default:
	}
}

func TestSchedulerNewRejectsUnsafeResourceBounds(t *testing.T) {
	base := Config{
		Workers: 1, QueueSize: 1, DeliveryQueueSize: 1, QueueRetry: time.Second,
		MaxBackoff: time.Minute, MaxCount: 20, PayloadSize: 32,
	}
	prober := newControlledProber()
	sink := &channelSink{batches: make(chan []sample.Sample, 1)}
	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{name: "zero max count", mutate: func(c *Config) { c.MaxCount = 0 }},
		{name: "max count above hard cap", mutate: func(c *Config) { c.MaxCount = MaxProbeCount + 1 }},
		{name: "payload above maximum", mutate: func(c *Config) { c.PayloadSize = MaxPayloadSize + 1 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := base
			tt.mutate(&config)
			if _, err := New(config, prober, sink, promslog.NewNopLogger(), Metrics{}); err == nil {
				t.Fatal("New() accepted unsafe resource bounds")
			}
		})
	}
}

func TestProbeCycleBudgetIsBoundedAndIndependentOfCount(t *testing.T) {
	if got := probeCycleBudget(3 * time.Second); got != 4*time.Second {
		t.Fatalf("probeCycleBudget(3s) = %s, want 4s", got)
	}
	if got := probeCycleBudget(100 * time.Millisecond); got != 200*time.Millisecond {
		t.Fatalf("probeCycleBudget(100ms) = %s, want 200ms", got)
	}
}

func sentCountFromBatch(t *testing.T, batch []sample.Sample) float64 {
	t.Helper()
	for _, s := range batch {
		if s.Name == "ping_rtt_snt_count" {
			return s.Value
		}
	}
	t.Fatal("batch did not contain ping_rtt_snt_count")
	return 0
}

func testProfiles() *snmpconfig.Config {
	return &snmpconfig.Config{
		Modules: map[string]*snmpconfig.Module{"if_mib": {}},
		Auths:   map[string]*snmpconfig.Auth{"public_v2": {Version: 2}},
	}
}
