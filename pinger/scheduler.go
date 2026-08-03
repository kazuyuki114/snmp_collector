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

// Package pinger implements active ICMP reachability monitoring as a job
// kind independent of SNMP polling (mục 11). It schedules, probes, and
// reports network_exporter-compatible ping_* metrics for every device whose
// inventory entry enables ping.
package pinger

import (
	"container/heap"
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"sort"
	"sync"
	"time"

	"github.com/prometheus/snmp_exporter/inventory"
	"github.com/prometheus/snmp_exporter/sample"
)

var (
	ErrNotStarted = errors.New("ping scheduler is not started")
	ErrStopped    = errors.New("ping scheduler is stopped")
)

// Config controls bounded ping scheduler resources and retry behavior. It is
// independent of the SNMP scheduler.Config (mục 11.3): ping typically runs
// at a higher frequency with a much cheaper per-job cost.
type Config struct {
	Workers           int
	QueueSize         int
	DeliveryQueueSize int
	Jitter            time.Duration
	QueueRetry        time.Duration
	MaxBackoff        time.Duration
	MaxCount          int
	PayloadSize       int
	MetricPrefix      string
}

// Sink receives immutable batches outside probing workers.
type Sink interface {
	Write(context.Context, []sample.Sample) error
}

type targetState struct {
	deviceID          string
	labels            map[string]string
	target            string
	interval          time.Duration
	timeout           time.Duration
	count             int
	nextRun           time.Time
	runningGeneration uint64
	failureCount      uint32
	generation        uint64
	heapIndex         int
	totals            CounterTotals
}

type probeJob struct {
	deviceID    string
	generation  uint64
	target      string
	count       int
	timeout     time.Duration
	payloadSize int
}

type probeCompletion struct {
	deviceID   string
	generation uint64
	finishedAt time.Time
	result     Result
	err        error
}

type reconcileRequest struct {
	desired map[string]*targetState
	done    chan error
}

// Scheduler owns per-device ping timing state in one event loop, mirroring
// scheduler.Scheduler's shape but decoupled from SNMP profiles/credentials.
type Scheduler struct {
	config  Config
	prober  Prober
	sink    Sink
	logger  *slog.Logger
	metrics Metrics

	clock     clock
	jitterFn  func(time.Duration) time.Duration
	newPollID func() (string, error)

	jobs       chan probeJob
	completed  chan probeCompletion
	deliveries chan []sample.Sample
	reconcile  chan reconcileRequest

	mu      sync.Mutex
	started bool
	cancel  context.CancelFunc
	stopped chan struct{}
	wg      sync.WaitGroup
}

// New creates a ping scheduler without starting goroutines.
func New(config Config, prober Prober, sink Sink, logger *slog.Logger, metrics Metrics) (*Scheduler, error) {
	if config.Workers <= 0 {
		return nil, fmt.Errorf("ping scheduler workers must be positive")
	}
	if config.QueueSize <= 0 {
		return nil, fmt.Errorf("ping scheduler queue size must be positive")
	}
	if config.DeliveryQueueSize <= 0 {
		return nil, fmt.Errorf("ping scheduler delivery queue size must be positive")
	}
	if config.Jitter < 0 {
		return nil, fmt.Errorf("ping scheduler jitter must not be negative")
	}
	if config.QueueRetry <= 0 {
		return nil, fmt.Errorf("ping scheduler queue retry must be positive")
	}
	if config.MaxBackoff <= 0 {
		return nil, fmt.Errorf("ping scheduler max backoff must be positive")
	}
	if config.MaxCount <= 0 {
		return nil, fmt.Errorf("ping scheduler max count must be positive")
	}
	if config.MaxCount > MaxProbeCount {
		return nil, fmt.Errorf("ping scheduler max count %d exceeds hard maximum %d", config.MaxCount, MaxProbeCount)
	}
	if config.PayloadSize <= 0 {
		return nil, fmt.Errorf("ping scheduler payload size must be positive")
	}
	if config.PayloadSize > MaxPayloadSize {
		return nil, fmt.Errorf("ping scheduler payload size %d exceeds maximum %d", config.PayloadSize, MaxPayloadSize)
	}
	if prober == nil {
		return nil, fmt.Errorf("ping scheduler prober is required")
	}
	if sink == nil {
		return nil, fmt.Errorf("ping scheduler sink is required")
	}
	if logger == nil {
		return nil, fmt.Errorf("ping scheduler logger is required")
	}

	return &Scheduler{
		config:     config,
		prober:     prober,
		sink:       sink,
		logger:     logger,
		metrics:    metrics,
		clock:      realClock{},
		jitterFn:   randomJitter,
		newPollID:  randomPollID,
		jobs:       make(chan probeJob, config.QueueSize),
		completed:  make(chan probeCompletion, config.Workers),
		deliveries: make(chan []sample.Sample, config.DeliveryQueueSize),
		reconcile:  make(chan reconcileRequest),
		stopped:    make(chan struct{}),
	}, nil
}

// Start launches the scheduler event loop, worker pool, and isolated
// delivery loop. A Scheduler cannot be restarted after Stop.
func (s *Scheduler) Start(parent context.Context) error {
	if parent == nil {
		return fmt.Errorf("ping scheduler context is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return fmt.Errorf("ping scheduler already started")
	}
	s.started = true
	ctx, cancel := context.WithCancel(parent)
	s.cancel = cancel

	if s.metrics.Up != nil {
		// Up becomes 1 after the first inventory has passed DNS/socket
		// capability checks and has been applied successfully.
		s.metrics.Up.Set(0)
	}

	s.wg.Add(1)
	go s.run(ctx)
	for workerID := 0; workerID < s.config.Workers; workerID++ {
		s.wg.Add(1)
		go s.worker(ctx, workerID)
	}
	s.wg.Add(1)
	go s.deliver(ctx)
	go func() {
		s.wg.Wait()
		close(s.stopped)
	}()
	return nil
}

// Reconcile atomically applies an inventory snapshot: devices with
// ping.enabled=true (and the device itself enabled) are scheduled; all
// others are removed. Counter totals persist across reconciles that keep a
// device scheduled, so hot reload does not reset ping_rtt_snt_* counters.
func (s *Scheduler) Reconcile(ctx context.Context, snapshot *inventory.Snapshot) error {
	if ctx == nil {
		return fmt.Errorf("reconcile context is required")
	}
	s.mu.Lock()
	started := s.started
	s.mu.Unlock()
	if !started {
		return ErrNotStarted
	}

	desired, err := buildDesired(snapshot, s.config.MaxCount)
	if err != nil {
		return err
	}
	if checker, ok := s.prober.(TargetChecker); ok {
		targets := make([]string, 0, len(desired))
		for _, state := range desired {
			targets = append(targets, state.target)
		}
		sort.Strings(targets)
		if err := checker.CheckTargets(ctx, targets); err != nil {
			return fmt.Errorf("validate ping targets: %w", err)
		}
	}

	request := reconcileRequest{desired: desired, done: make(chan error, 1)}
	select {
	case s.reconcile <- request:
	case <-s.stopped:
		return ErrStopped
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-request.done:
		if err == nil && s.metrics.Up != nil {
			s.metrics.Up.Set(1)
		}
		return err
	case <-s.stopped:
		return ErrStopped
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Stop cancels scheduled and active probes, then waits for owned goroutines.
func (s *Scheduler) Stop(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("stop context is required")
	}
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return ErrNotStarted
	}
	cancel := s.cancel
	s.mu.Unlock()
	cancel()
	if s.metrics.Up != nil {
		s.metrics.Up.Set(0)
	}

	select {
	case <-s.stopped:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Scheduler) run(ctx context.Context) {
	defer s.wg.Done()
	defer close(s.jobs)

	states := make(map[string]*targetState)
	schedule := &targetHeap{}
	var nextGeneration uint64
	heap.Init(schedule)
	timer := s.clock.NewTimer(24 * time.Hour)
	defer timer.Stop()

	for {
		s.resetTimer(timer, schedule)
		select {
		case <-ctx.Done():
			return
		case request := <-s.reconcile:
			request.done <- s.applyReconcile(states, schedule, request.desired, &nextGeneration, s.clock.Now())
		case completion := <-s.completed:
			s.handleCompletion(states, schedule, completion)
		case <-timer.C():
			s.dispatchDue(schedule, s.clock.Now())
		}
	}
}

func (s *Scheduler) applyReconcile(states map[string]*targetState, schedule *targetHeap, desired map[string]*targetState, nextGeneration *uint64, now time.Time) error {
	for id, current := range states {
		next, exists := desired[id]
		if !exists {
			schedule.remove(current)
			delete(states, id)
			continue
		}
		if samePingRuntime(current, next) {
			delete(desired, id)
			continue
		}
		current.labels = next.labels
		current.target = next.target
		current.interval = next.interval
		current.timeout = next.timeout
		current.count = next.count
		current.failureCount = 0
		current.generation = allocateGeneration(nextGeneration)
		current.nextRun = now.Add(s.jitterFn(s.config.Jitter))
		schedule.schedule(current)
		delete(desired, id)
	}

	for id, state := range desired {
		state.nextRun = now.Add(s.jitterFn(s.config.Jitter))
		state.generation = allocateGeneration(nextGeneration)
		state.heapIndex = -1
		states[id] = state
		schedule.schedule(state)
	}

	if s.metrics.Targets != nil {
		s.metrics.Targets.Set(float64(len(states)))
	}
	return nil
}

func buildDesired(snapshot *inventory.Snapshot, maxCount int) (map[string]*targetState, error) {
	if snapshot == nil {
		return nil, fmt.Errorf("inventory snapshot is required")
	}
	desired := make(map[string]*targetState)
	for id, device := range snapshot.Devices() {
		if !device.Enabled || !device.Ping.Enabled {
			continue
		}
		if device.Ping.Count <= 0 || device.Ping.Count > maxCount {
			return nil, fmt.Errorf("ping count %d for device %q must be between 1 and %d", device.Ping.Count, id, maxCount)
		}
		desired[id] = &targetState{
			deviceID:  id,
			labels:    device.Labels,
			target:    device.Ping.Target,
			interval:  device.Ping.Interval,
			timeout:   device.Ping.Timeout,
			count:     device.Ping.Count,
			heapIndex: -1,
		}
	}
	return desired, nil
}

func allocateGeneration(next *uint64) uint64 {
	(*next)++
	if *next == 0 {
		// A wrap would require more reconciled state instances than a process
		// can create in practice. Keep zero reserved for "not running".
		(*next)++
	}
	return *next
}

func samePingRuntime(current, next *targetState) bool {
	return current.target == next.target &&
		current.interval == next.interval &&
		current.timeout == next.timeout &&
		current.count == next.count &&
		maps.Equal(current.labels, next.labels)
}

func (s *Scheduler) resetTimer(timer timer, schedule *targetHeap) {
	duration := 24 * time.Hour
	if schedule.Len() > 0 {
		duration = (*schedule)[0].nextRun.Sub(s.clock.Now())
		if duration < 0 {
			duration = 0
		}
	}
	timer.Reset(duration)
}

func (s *Scheduler) dispatchDue(schedule *targetHeap, now time.Time) {
	for schedule.Len() > 0 {
		state := (*schedule)[0]
		if state.nextRun.After(now) {
			break
		}
		heap.Pop(schedule)
		if state.runningGeneration != 0 {
			s.incSkipped("overlap")
			state.nextRun = nextScheduledRun(state.nextRun, state.interval, now)
			schedule.schedule(state)
			continue
		}

		job := probeJob{
			deviceID:    state.deviceID,
			generation:  state.generation,
			target:      state.target,
			count:       state.count,
			timeout:     state.timeout,
			payloadSize: s.config.PayloadSize,
		}
		select {
		case s.jobs <- job:
			state.runningGeneration = job.generation
			state.nextRun = nextScheduledRun(state.nextRun, state.interval, now)
		default:
			s.incSkipped("queue_full")
			state.nextRun = now.Add(s.config.QueueRetry)
		}
		schedule.schedule(state)
	}
	if s.metrics.QueueDepth != nil {
		s.metrics.QueueDepth.Set(float64(len(s.jobs)))
	}
}

func (s *Scheduler) handleCompletion(states map[string]*targetState, schedule *targetHeap, completion probeCompletion) {
	if completion.err != nil {
		s.logger.Warn("Device ping failed",
			"component", "pinger",
			"device_id", completion.deviceID,
			"ping_target", completion.result.Target,
			"ping_sent", completion.result.Sent,
			"ping_received", completion.result.Received,
			"ping_loss_percent", completion.result.LossPercent,
			"err", completion.err,
		)
	} else {
		s.logger.Debug("Device ping completed",
			"component", "pinger",
			"device_id", completion.deviceID,
			"ping_target", completion.result.Target,
			"ping_sent", completion.result.Sent,
			"ping_received", completion.result.Received,
			"ping_loss_percent", completion.result.LossPercent,
		)
	}

	state, exists := states[completion.deviceID]
	if !exists {
		return
	}
	if state.runningGeneration != completion.generation {
		// The device was removed and re-added while an older probe was still
		// running. Its completion must not clear or publish the new instance.
		return
	}
	state.runningGeneration = 0

	if completion.generation != state.generation {
		state.failureCount = 0
		if !state.nextRun.After(completion.finishedAt) {
			state.nextRun = completion.finishedAt.Add(s.jitterFn(s.config.Jitter))
		}
		schedule.schedule(state)
		return
	}

	if completion.err == nil {
		state.totals = state.totals.Add(completion.result)
		pollID, err := s.newPollID()
		if err != nil {
			s.incSkipped("poll_id_error")
			s.logger.Error("Dropping ping samples because poll ID generation failed", "component", "pinger", "device_id", completion.deviceID, "err", err)
		} else {
			s.enqueueDelivery(BuildSamples(
				completion.result,
				state.totals,
				s.config.MetricPrefix,
				completion.deviceID,
				pollID,
				state.labels,
				completion.finishedAt.UnixMilli(),
			))
		}
	}

	if completion.err != nil {
		state.failureCount++
		state.nextRun = completion.finishedAt.Add(s.backoff(state.interval, state.failureCount))
		schedule.schedule(state)
		return
	}
	state.failureCount = 0
	if !state.nextRun.After(completion.finishedAt) {
		state.nextRun = nextScheduledRun(state.nextRun, state.interval, completion.finishedAt)
	}
	schedule.schedule(state)
}

func (s *Scheduler) worker(ctx context.Context, workerID int) {
	defer s.wg.Done()
	logger := s.logger.With("component", "pinger-worker", "worker", workerID)
	for {
		select {
		case <-ctx.Done():
			return
		case job, ok := <-s.jobs:
			if !ok {
				return
			}
			if ctx.Err() != nil {
				return
			}
			if s.metrics.QueueDepth != nil {
				s.metrics.QueueDepth.Set(float64(len(s.jobs)))
			}
			if s.metrics.WorkerActive != nil {
				s.metrics.WorkerActive.Inc()
			}
			probeCtx, cancel := context.WithTimeout(ctx, probeCycleBudget(job.timeout))
			result, err := s.prober.Probe(probeCtx, job.target, job.count, job.timeout, job.payloadSize)
			cancel()
			finishedAt := s.clock.Now()
			if s.metrics.WorkerActive != nil {
				s.metrics.WorkerActive.Dec()
			}
			completion := probeCompletion{
				deviceID:   job.deviceID,
				generation: job.generation,
				finishedAt: finishedAt,
				result:     result,
				err:        err,
			}
			select {
			case s.completed <- completion:
			case <-ctx.Done():
				logger.Debug("Dropping ping completion during shutdown", "device_id", job.deviceID)
				return
			}
		}
	}
}

func probeCycleBudget(timeout time.Duration) time.Duration {
	// Keep a small scheduler-level guard window beyond the prober's socket
	// deadline so ordinary packet loss is returned as a successful down result,
	// not misclassified as context cancellation. The budget remains O(timeout),
	// independent of packet count.
	headroom := min(timeout, time.Second)
	const maxDuration = time.Duration(1<<63 - 1)
	if timeout > maxDuration-headroom {
		return maxDuration
	}
	return timeout + headroom
}

func (s *Scheduler) enqueueDelivery(samples []sample.Sample) {
	if len(samples) == 0 {
		return
	}
	select {
	case s.deliveries <- samples:
	default:
		s.incSkipped("delivery_queue_full")
	}
}

func (s *Scheduler) deliver(ctx context.Context) {
	defer s.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case batch := <-s.deliveries:
			if err := s.sink.Write(ctx, batch); err != nil && ctx.Err() == nil {
				s.logger.Warn("Output rejected ping sample batch", "component", "pinger", "err", err)
			}
		}
	}
}

func (s *Scheduler) backoff(interval time.Duration, failures uint32) time.Duration {
	backoff := interval
	for count := uint32(1); count < failures && backoff < s.config.MaxBackoff; count++ {
		if backoff > s.config.MaxBackoff/2 {
			backoff = s.config.MaxBackoff
			break
		}
		backoff *= 2
	}
	if backoff > s.config.MaxBackoff {
		backoff = s.config.MaxBackoff
	}
	if backoff == s.config.MaxBackoff {
		return backoff
	}
	maximumJitter := min(s.config.Jitter, s.config.MaxBackoff-backoff)
	return backoff + s.jitterFn(maximumJitter)
}

func (s *Scheduler) incSkipped(reason string) {
	if s.metrics.PollSkipped != nil {
		s.metrics.PollSkipped.WithLabelValues(reason).Inc()
	}
}

func nextScheduledRun(previous time.Time, interval time.Duration, now time.Time) time.Time {
	next := previous.Add(interval)
	if next.After(now) {
		return next
	}
	missed := now.Sub(next)/interval + 1
	return next.Add(missed * interval)
}

func randomJitter(maximum time.Duration) time.Duration {
	if maximum <= 0 {
		return 0
	}
	if maximum == time.Duration(1<<63-1) {
		return time.Duration(rand.Int64())
	}
	return time.Duration(rand.Int64N(int64(maximum) + 1))
}

func randomPollID() (string, error) {
	var id [16]byte
	if _, err := crand.Read(id[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(id[:]), nil
}
