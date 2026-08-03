# SNMP Collector

`snmp_collector` actively polls an inventory of SNMP devices and sends the
resulting samples to a Prometheus Remote Write compatible endpoint. It does not
provide the pull-based `/snmp` exporter endpoint.

The polling and PDU conversion core is derived from
[`prometheus/snmp_exporter`](https://github.com/prometheus/snmp_exporter), so
the generated `snmp.yml` format and generator remain compatible.

## Configuration

The collector requires all three configuration layers:

- `snmp.yml` and optional additional `--config.file` files define modules and
  SNMP authentication profiles.
- `devices.yml` defines device addresses, profiles, authentication, schedules,
  and custom labels.
- `outputs.yml` defines the active Remote Write destination and queue.

Example device:

```yaml
devices:
  - id: core-switch-01
    address: udp://10.10.10.1:161
    profile: if_mib
    auth: site_v3
    interval: 60s
    timeout: 45s
    enabled: true
    labels:
      site: dc01
      role: core
```

Every output series automatically receives `device_id` and `device_ip` labels.
The `device_ip` value is extracted from the inventory address without the
transport or port.

## Build

Go 1.25 or newer is required. The release tooling uses the Go version declared
in `.promu.yml`.

```sh
go build -o bin/snmp_collector .
go test ./...
```

The Prometheus release tooling is also available:

```sh
make build
```

## Validate configuration

Both `--inventory.file` and `--output.file` are mandatory.
Copy `auth.example.yml` to the ignored `auth.yml`, set the referenced
environment variables, and enable environment expansion.

```sh
./bin/snmp_collector \
  --config.file=snmp.yml \
  --config.file=auth.yml \
  --config.expand-environment-variables \
  --inventory.file=devices.yml \
  --output.file=outputs.yml \
  --dry-run
```

## Run

```sh
./bin/snmp_collector \
  --config.file=snmp.yml \
  --config.file=auth.yml \
  --config.expand-environment-variables \
  --inventory.file=devices.yml \
  --output.file=outputs.yml
```

The operational HTTP server listens on `:9116` by default.

| Endpoint | Purpose |
|---|---|
| `/metrics` | Internal collector, scheduler, Go runtime, and output metrics |
| `/-/healthy` | Liveness check |
| `/readyz` | Output pipeline readiness check |
| `POST /-/reload` | Reload profiles, authentication, inventory, and output |

The device metrics themselves are sent through Remote Write; they are not
served by `/metrics`. The removed `/snmp` and `/config` endpoints return 404.

Remote Write delivery failures are logged at warning level on the first failed
attempt and then at attempts 2, 4, 8, and so on to avoid log flooding. A
successful request after an outage emits a recovery log, while non-retryable
failures warn that the affected batch was dropped. Logs never include request
headers, credentials, payloads, or response bodies.

## Reload

Reload all configuration without restarting:

```sh
curl -X POST http://localhost:9116/-/reload
```

Sending `SIGHUP` performs the same operation. The collector parses and
validates all files, prepares the replacement output, reconciles the scheduler,
and then activates the new output. Validation, output startup, or scheduler
reconciliation failures leave the previous runtime active.

## Ping (ICMP) monitoring

The collector actively pings every device that has ping enabled, on its own
schedule independent of SNMP polling (see `ping.*` flags and the per-device
`ping:` block in `devices.yml`). By default it uses **unprivileged** ICMP
sockets (`--ping.privileged=false`), which requires the Linux kernel to allow
the collector's group to open them via `net.ipv4.ping_group_range`.
Each cycle is bounded by `--ping.max-count` (default `20`), and all echo
requests in a cycle share one timeout window so packet loss does not hold a
worker for `count × timeout`.

### Scoping ping permission to the collector's group only

`net.ipv4.ping_group_range` takes a GID range `<low> <high>`. Setting
`low == high == <the collector's group GID>` restricts unprivileged ICMP to
that one group instead of opening it to every process on the host.

```sh
# 1. Create a dedicated system user/group for the collector (if not already present)
sudo groupadd --system snmp-collector
sudo useradd --system --gid snmp-collector --no-create-home --shell /usr/sbin/nologin snmp-collector

# 2. Look up the GID that was just created
getent group snmp-collector
# e.g. snmp-collector:x:998:

# 3. Allow only that GID to open unprivileged ICMP sockets
sudo sysctl -w net.ipv4.ping_group_range="998 998"

# 4. Persist the setting across reboots
echo 'net.ipv4.ping_group_range = 998 998' | sudo tee /etc/sysctl.d/99-snmp-collector-ping.conf
sudo sysctl --system

# 5. Run the snmp_collector service as that user/group
#    (systemd unit: User=snmp-collector, Group=snmp-collector)
```

After this, only processes running with the `snmp-collector` group can open
unprivileged ICMP sockets — every other user or service on the host still
gets `permission denied`, exactly as before. No collector flag changes:
`--ping.privileged` stays `false`; only the OS-level scope of who may use
unprivileged ICMP is narrowed.

`net.ipv4.ping_group_range` is namespaced per network namespace on modern
kernels. In Docker, pass it explicitly with `--sysctl
net.ipv4.ping_group_range="998 998"` (Docker blocks sysctl changes from
inside a container otherwise); in Kubernetes, set it under the Pod's
`securityContext.sysctls` (the cluster must allow that sysctl). If the
container runs the collector as its only process, scoping to `0
2147483647` inside that already-isolated network namespace is equally safe.

## Container

The image expects `devices.yml` and `outputs.yml` to be mounted at runtime;
site credentials should not be baked into an image.

```sh
docker run --rm -p 9116:9116 \
  -v "$PWD/devices.yml:/etc/snmp_collector/devices.yml:ro" \
  -v "$PWD/outputs.yml:/etc/snmp_collector/outputs.yml:ro" \
  -v "$PWD/auth.yml:/etc/snmp_collector/auth.yml:ro" \
  snmp-collector:local \
  --config.file=/etc/snmp_collector/snmp.yml \
  --config.file=/etc/snmp_collector/auth.yml \
  --config.expand-environment-variables \
  --inventory.file=/etc/snmp_collector/devices.yml \
  --output.file=/etc/snmp_collector/outputs.yml
```

## Generating profiles

The checked-in `snmp.yml` covers common hardware. To add vendor MIBs or change
walked objects, use the generator under [`generator/`](generator/README.md).
