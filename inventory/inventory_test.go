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

package inventory

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/snmp_exporter/config"
)

func TestLoaderLoad(t *testing.T) {
	directory := t.TempDir()
	content := strings.Join([]string{
		"apiVersion: snmpcollector.io/v1alpha1",
		"kind: DeviceList",
		"devices:",
		"  - id: core-switch-01",
		"    address: udp://192.0.2.1:161",
		"    profile: if_mib",
		"    auth: public_v2",
		"    interval: 1m",
		"    timeout: 45s",
		"    labels:",
		"      site: dc01",
		"  - id: disabled-switch",
		"    address: tcp://switch.example.com:161",
		"    profile: if_mib",
		"    auth: public_v2",
		"    enabled: false",
		"",
	}, "\n")
	writeFile(t, filepath.Join(directory, "core.yml"), content)

	loader := NewLoader(time.Minute, 45*time.Second)
	snapshot, err := loader.Load([]string{filepath.Join(directory, "*.yml")}, testProfiles())
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}
	if snapshot.Len() != 2 {
		t.Fatalf("snapshot.Len() = %d, want 2", snapshot.Len())
	}
	if len(snapshot.Revision()) != 64 {
		t.Fatalf("revision length = %d, want 64", len(snapshot.Revision()))
	}

	core, ok := snapshot.Device("core-switch-01")
	if !ok {
		t.Fatal("core-switch-01 was not loaded")
	}
	if !core.Enabled || core.Interval != time.Minute || core.Timeout != 45*time.Second {
		t.Fatalf("core-switch-01 scheduling config = enabled:%v interval:%s timeout:%s", core.Enabled, core.Interval, core.Timeout)
	}
	if core.Labels["site"] != "dc01" {
		t.Fatalf("core-switch-01 site label = %q, want dc01", core.Labels["site"])
	}
	disabled, ok := snapshot.Device("disabled-switch")
	if !ok || disabled.Enabled {
		t.Fatalf("disabled-switch = %#v, want a disabled device", disabled)
	}
	if disabled.Interval != time.Minute || disabled.Timeout != 45*time.Second {
		t.Fatalf("default scheduling config = %s/%s, want 1m/45s", disabled.Interval, disabled.Timeout)
	}

	core.Labels["site"] = "mutated"
	all := snapshot.Devices()
	all["core-switch-01"] = DeviceSnapshot{}
	stored, _ := snapshot.Device("core-switch-01")
	if stored.Labels["site"] != "dc01" || stored.ID != "core-switch-01" {
		t.Fatalf("callers mutated the stored snapshot: %#v", stored)
	}

	second, err := loader.Load([]string{filepath.Join(directory, "*.yml")}, testProfiles())
	if err != nil {
		t.Fatalf("second Load() returned unexpected error: %v", err)
	}
	if second.Revision() != snapshot.Revision() {
		t.Fatalf("unchanged inventory revision changed from %q to %q", snapshot.Revision(), second.Revision())
	}
}

func TestLoaderLoadPingDefaultsAndOverrides(t *testing.T) {
	directory := t.TempDir()
	content := strings.Join([]string{
		"apiVersion: snmpcollector.io/v1alpha1",
		"kind: DeviceList",
		"devices:",
		"  - id: default-ping",
		"    address: udp://192.0.2.1:161",
		"    profile: if_mib",
		"    auth: public_v2",
		"    interval: 1m",
		"    timeout: 45s",
		"  - id: overridden-ping",
		"    address: udp://192.0.2.2:161",
		"    profile: if_mib",
		"    auth: public_v2",
		"    interval: 1m",
		"    timeout: 45s",
		"    ping:",
		"      target: 198.51.100.9",
		"      interval: 5s",
		"      timeout: 1s",
		"      count: 3",
		"  - id: ping-disabled",
		"    address: udp://192.0.2.3:161",
		"    profile: if_mib",
		"    auth: public_v2",
		"    interval: 1m",
		"    timeout: 45s",
		"    ping:",
		"      enabled: false",
		"",
	}, "\n")
	writeFile(t, filepath.Join(directory, "core.yml"), content)

	loader := NewLoader(time.Minute, 45*time.Second).WithPingDefaults(PingDefaults{
		Enabled:  true,
		Interval: 15 * time.Second,
		Timeout:  3 * time.Second,
		Count:    5,
	})
	snapshot, err := loader.Load([]string{filepath.Join(directory, "*.yml")}, testProfiles())
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}

	defaultPing, ok := snapshot.Device("default-ping")
	if !ok {
		t.Fatal("default-ping was not loaded")
	}
	want := PingSnapshot{Enabled: true, Target: "192.0.2.1", Interval: 15 * time.Second, Timeout: 3 * time.Second, Count: 5}
	if defaultPing.Ping != want {
		t.Fatalf("default-ping.Ping = %#v, want %#v", defaultPing.Ping, want)
	}

	overridden, ok := snapshot.Device("overridden-ping")
	if !ok {
		t.Fatal("overridden-ping was not loaded")
	}
	wantOverridden := PingSnapshot{Enabled: true, Target: "198.51.100.9", Interval: 5 * time.Second, Timeout: time.Second, Count: 3}
	if overridden.Ping != wantOverridden {
		t.Fatalf("overridden-ping.Ping = %#v, want %#v", overridden.Ping, wantOverridden)
	}

	disabled, ok := snapshot.Device("ping-disabled")
	if !ok {
		t.Fatal("ping-disabled was not loaded")
	}
	if disabled.Ping != (PingSnapshot{}) {
		t.Fatalf("ping-disabled.Ping = %#v, want zero value", disabled.Ping)
	}
}

func TestLoaderLoadPingGloballyDisabledByDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "devices.yml")
	writeFile(t, path, validDeviceYAML(""))

	loader := NewLoader(time.Minute, 45*time.Second)
	snapshot, err := loader.Load([]string{path}, testProfiles())
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}
	device, ok := snapshot.Device("core-switch-01")
	if !ok {
		t.Fatal("core-switch-01 was not loaded")
	}
	if device.Ping.Enabled {
		t.Fatalf("device.Ping.Enabled = true, want false when PingDefaults is zero")
	}
}

func TestLoaderLoadPingOnlyDeviceWithoutProfile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "devices.yml")
	content := strings.Join([]string{
		"apiVersion: snmpcollector.io/v1alpha1",
		"kind: DeviceList",
		"devices:",
		"  - id: iot-sensor-01",
		"    address: udp://192.0.2.50",
		"    ping:",
		"      interval: 5s",
		"",
	}, "\n")
	writeFile(t, path, content)

	loader := NewLoader(time.Minute, 45*time.Second).WithPingDefaults(PingDefaults{
		Enabled: true, Interval: 15 * time.Second, Timeout: 3 * time.Second, Count: 5,
	})
	snapshot, err := loader.Load([]string{path}, testProfiles())
	if err != nil {
		t.Fatalf("Load() returned unexpected error for a ping-only device: %v", err)
	}

	device, ok := snapshot.Device("iot-sensor-01")
	if !ok {
		t.Fatal("iot-sensor-01 was not loaded")
	}
	if device.Profile != "" || device.Auth != "" {
		t.Fatalf("device.Profile/Auth = %q/%q, want both empty for a ping-only device", device.Profile, device.Auth)
	}
	want := PingSnapshot{Enabled: true, Target: "192.0.2.50", Interval: 5 * time.Second, Timeout: 3 * time.Second, Count: 5}
	if device.Ping != want {
		t.Fatalf("iot-sensor-01.Ping = %#v, want %#v", device.Ping, want)
	}
}

func TestLoaderValidationRejectsPartialProfileAuth(t *testing.T) {
	deviceYAML := func(extraLine string) string {
		return strings.Join([]string{
			"apiVersion: snmpcollector.io/v1alpha1",
			"kind: DeviceList",
			"devices:",
			"  - id: core-switch-01",
			"    address: udp://192.0.2.1:161",
			"    interval: 1m",
			"    timeout: 45s",
			extraLine,
			"",
		}, "\n")
	}
	tests := []struct {
		name string
		body string
	}{
		{name: "profile without auth", body: deviceYAML("    profile: if_mib")},
		{name: "auth without profile", body: deviceYAML("    auth: public_v2")},
	}
	loader := NewLoader(time.Minute, 45*time.Second)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "devices.yml")
			writeFile(t, path, tt.body)
			_, err := loader.Load([]string{path}, testProfiles())
			if err == nil || !strings.Contains(err.Error(), "must both be set") {
				t.Fatalf("Load() error = %v, want a profile/auth pairing error", err)
			}
		})
	}
}

func TestLoaderValidationPing(t *testing.T) {
	tests := []struct {
		name         string
		pingDefaults PingDefaults
		extra        string
		wantErr      string
	}{
		{
			name: "ping interval below timeout",
			pingDefaults: PingDefaults{
				Enabled: true, Interval: 15 * time.Second, Timeout: 3 * time.Second, Count: 5,
			},
			extra:   "    ping:\n      interval: 1s\n      timeout: 5s\n",
			wantErr: "ping interval",
		},
		{
			name: "device enables ping but default count is unset",
			pingDefaults: PingDefaults{
				Enabled: false, Interval: 15 * time.Second, Timeout: 3 * time.Second, Count: 0,
			},
			extra:   "    ping:\n      enabled: true\n",
			wantErr: "ping count must be positive",
		},
		{
			name: "device count exceeds configured maximum",
			pingDefaults: PingDefaults{
				Enabled: true, Interval: 15 * time.Second, Timeout: 3 * time.Second, Count: 3, MaxCount: 4,
			},
			extra:   "    ping:\n      count: 5\n",
			wantErr: "exceeds maximum 4",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			loader := NewLoader(time.Minute, 45*time.Second).WithPingDefaults(tt.pingDefaults)
			path := filepath.Join(t.TempDir(), "devices.yml")
			writeFile(t, path, validDeviceYAML(tt.extra))
			_, err := loader.Load([]string{path}, testProfiles())
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Load() error = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoaderValidation(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantErr    string
		notInError string
	}{
		{name: "unknown field", body: validDeviceYAML("    unknown: true\n"), wantErr: "field unknown not found"},
		{name: "unsupported API", body: strings.Replace(validDeviceYAML(""), APIVersion, "snmpcollector.io/v9", 1), wantErr: "unsupported apiVersion"},
		{
			name: "duplicate ID",
			body: validDeviceYAML("") + strings.Join([]string{
				"  - id: core-switch-01",
				"    address: udp://192.0.2.2:161",
				"    profile: if_mib",
				"    auth: public_v2",
				"    interval: 1m",
				"    timeout: 30s",
				"",
			}, "\n"),
			wantErr: "duplicate device ID",
		},
		{name: "missing ID", body: strings.Replace(validDeviceYAML(""), "core-switch-01", "", 1), wantErr: "device ID is required"},
		{
			name:       "credentials in address",
			body:       strings.Replace(validDeviceYAML(""), "udp://192.0.2.1:161", "udp://secret-user:secret-password@192.0.2.1:161", 1),
			wantErr:    "must not contain credentials",
			notInError: "secret-password",
		},
		{name: "invalid transport", body: strings.Replace(validDeviceYAML(""), "udp://", "http://", 1), wantErr: "must use udp or tcp"},
		{name: "unknown profile", body: strings.Replace(validDeviceYAML(""), "profile: if_mib", "profile: missing", 1), wantErr: "profile \"missing\" does not exist"},
		{name: "unknown auth", body: strings.Replace(validDeviceYAML(""), "auth: public_v2", "auth: missing", 1), wantErr: "auth \"missing\" does not exist"},
		{name: "interval below timeout", body: strings.Replace(validDeviceYAML(""), "interval: 1m", "interval: 10s", 1), wantErr: "must be greater than or equal to timeout"},
		{name: "reserved label", body: validDeviceYAML("    labels:\n      __name__: forbidden\n"), wantErr: "is reserved"},
	}

	loader := NewLoader(time.Minute, 45*time.Second)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "devices.yml")
			writeFile(t, path, tt.body)
			_, err := loader.Load([]string{path}, testProfiles())
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Load() error = %v, want error containing %q", err, tt.wantErr)
			}
			if tt.notInError != "" && strings.Contains(err.Error(), tt.notInError) {
				t.Fatalf("Load() error leaked %q: %v", tt.notInError, err)
			}
		})
	}
}

func TestStoreKeepsLastKnownGoodSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "devices.yml")
	writeFile(t, path, validDeviceYAML(""))
	loader := NewLoader(time.Minute, 45*time.Second)
	store := &Store{}

	if err := store.Reload(loader, []string{path}, testProfiles()); err != nil {
		t.Fatalf("initial Reload() returned unexpected error: %v", err)
	}
	initial := store.Current()
	if initial == nil {
		t.Fatal("initial Reload() did not publish a snapshot")
	}

	writeFile(t, path, strings.Replace(validDeviceYAML(""), "profile: if_mib", "profile: missing", 1))
	if err := store.Reload(loader, []string{path}, testProfiles()); err == nil {
		t.Fatal("invalid Reload() returned nil error")
	}
	if store.Current() != initial {
		t.Fatal("invalid Reload() replaced the last-known-good snapshot")
	}
}

func testProfiles() *config.Config {
	return &config.Config{
		Modules: map[string]*config.Module{"if_mib": {}},
		Auths:   map[string]*config.Auth{"public_v2": {Version: 2}},
	}
}

func validDeviceYAML(extra string) string {
	return strings.Join([]string{
		"apiVersion: snmpcollector.io/v1alpha1",
		"kind: DeviceList",
		"devices:",
		"  - id: core-switch-01",
		"    address: udp://192.0.2.1:161",
		"    profile: if_mib",
		"    auth: public_v2",
		"    interval: 1m",
		"    timeout: 45s",
		extra,
	}, "\n")
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write test inventory: %v", err)
	}
}
