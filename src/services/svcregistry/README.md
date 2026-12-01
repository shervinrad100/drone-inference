# svcregistry

Service discovery, built by hand as a learning exercise. It's a phone book, not a proxy: services
register their address and send heartbeats, and a client looks up an address and then connects
directly, so the registry stays off the data path.

## What it does today

| Part | Where | State |
|---|---|---|
| Registry logic | `registry.go` | Done and tested |
| HTTP server | `main.go` | All five endpoints work and are tested. It shuts down gracefully |
| Client (`RegisterService`, `Heartbeat`, `KeepRegistered`) | [`internal/svc`](../../internal/svc/service.go) | inference-receiver and video-receiver register once they're listening, then run `KeepRegistered` in a goroutine to keep the lease alive. No tests yet. They reach the registry at `REGISTRY_URL` (compose: `http://svcregistry:8080`) and register `ADVERTISE_IP:LISTEN_PORT`. Each Dockerfile's `ENTRYPOINT` sets `ADVERTISE_IP` to the container's IP with `hostname -i`, and `LISTEN_PORT` is the port the service listens on. The request and response types, `RegisterInstanceRequest` and `RegisterInstanceResponse`, live there so the server and client share them |
| Deployment | `Dockerfile` | The `svcregistry` service in `docker-compose.yml`, on port 8080 inside the compose network |

## How the registry works

- `register` checks the address is `ip:port` with `svc.ValidAddress`, the same rule the client
  checks. Hostnames are rejected: replicas of one compose service share a DNS name, so they'd
  register the same address and replace each other. It also checks the name passes `svc.ValidServiceName`
  (lowercase letters, digits and `-`, at most 63 characters, the same rule every service checks its
  own name against), then gives the instance a new UUID. If an instance of that service is already
  at the same address, it's replaced: an address only registers again after a restart, so the old
  entry is stale.
- `lookup` and `list` return snapshots: copies the caller can't use to change the registry.
- `renewLease` is the heartbeat. It updates `lastSeen` and returns the instance. It rejects an
  instance marked `down`.
- `deregister` marks an instance `down`, so a service can shut down gracefully.
- `monitor` runs `cleanup` every second. Cleanup removes instances past the TTL or marked `down`,
  then any service with no instances left.
- One `sync.RWMutex` guards the map: lookups share it, and writes and cleanup take it alone.

Timings, in `registry.go`: a TTL of 10 s, defined as 3 heartbeats of 3 s + 1 s. The registry sends
the TTL to clients as `lease_duration_seconds`; the 3 s heartbeat is what it assumes they use. With
cleanup every second, an instance that stops heartbeating is removed 10–11 s after its last
heartbeat. A `down` instance still shows up in `lookup` and `list` until the next cleanup.

## HTTP API

The server listens on `:8080`, hardcoded for now. It has read, write and idle timeouts, so a slow
client can't hold a connection open forever.

| Method | Path | Calls | Success |
|---|---|---|---|
| `POST` | `/services/{serviceId}/instances` | `register` | **201** with the instance and its lease, and a `Location` header pointing at the instance |
| `GET` | `/services` | `list` | **200** with every service, keyed by name |
| `GET` | `/services/{serviceId}` | `lookup` | **200** with the service and all its instances |
| `DELETE` | `/services/{serviceId}/instances/{instanceId}` | `deregister` | **200** with the instance, now `down` |
| `PUT` | `/services/{serviceId}/instances/{instanceId}/lease` | `renewLease` (the heartbeat) | **200** with the instance and its lease |

Register takes `{"address": "ip:port"}`. The service name comes from the path, not the body.
Register and the heartbeat both answer with the instance and its lease:

```json
{"instance": {"id": "…", "address": "10.0.0.1:8080", "status": "live"}, "lease_duration_seconds": 10}
```

`lease_duration_seconds` is the TTL: an instance that doesn't heartbeat within it is removed. The
client works out how often to heartbeat from it.

`GET /services` returns an object keyed by service name, each value shaped like a `lookup` response:
`{"video-receiver": {"name": "video-receiver", "description": "", "instances": [...]}}`. An empty
registry returns `{}`. `json/v2` doesn't sort map keys, so the order changes between calls.

| Error | When |
|---|---|
| **400** | Register: malformed JSON, an unknown field, a wrong type, or an invalid address or service name (a missing address counts as invalid). Deregister and heartbeat: an `instanceId` that isn't a UUID |
| **404** | The service or instance isn't registered: it never was, it expired, or cleanup removed it. A name that fails `svc.ValidServiceName` can't be registered, so it's a 404 too |
| **409** | A heartbeat for an instance marked `down` |
| **413** | A register body over 4 KiB |

Errors are plain text from `http.Error`. Every 400 says only `bad request`.

A repeated `DELETE` gets a 200 until cleanup removes the instance, then a 404. Both mean the
instance is no longer registered.

On SIGINT or SIGTERM (`docker stop` sends SIGTERM), the server stops accepting connections, gives
in-flight requests up to 5 s to finish, and waits for the cleanup loop to stop. If the server
can't start, for example because the port is taken, it stops the cleanup loop and exits with
status 1.

## Tests

From `src/`:

```bash
go test -race ./services/svcregistry/
go vet -tags performance ./services/svcregistry/   # compile-checks the performance tests without running them
go test -tags performance -run 'Memory|Stall' -bench . -benchmem -v ./services/svcregistry
```

- `registry_test.go`: every registry method, the TTL boundary, the monitor loop, and concurrent
  access (run it with `-race`).
- `main_test.go`: every handler, through the router. Each test checks the status code, and the
  success tests also check the JSON body:
  - register: 201 with the instance and the lease; an unknown field, a wrong type or a missing
    address gets 400.
  - lookup: 200 with only that service's instances; an unregistered or invalid name gets 404.
  - list: 200 with every service, and `{}` for an empty registry.
  - deregister: 200, and the instance's next heartbeat is rejected while other instances' heartbeats
    still succeed. An unknown service, an unknown instance or another service's instance gets 404,
    and a malformed ID gets 400.
  - heartbeat: 200 with the lease, and `lastSeen` moves (under `synctest`); a `down` instance gets
    409, an unknown one 404 and a malformed ID 400.
- `registry_performance_test.go` (build tag `performance`, about 20 s): benchmarks for `cleanup`,
  `renewLease` and `register`, memory per instance, and a stall test. The stall test holds the write
  lock for 6, 9 and 12 s, standing in for a log write stuck on a full stdout pipe, and counts the
  live instances the registry drops. The file's header explains how to run it on a Raspberry Pi.

## Open work

- [ ] Errors: keep plain text, or return JSON `{"error": "..."}` that names the bad field, as planned
  in `internal/svc`? Pick one before the client has to parse them.
- [ ] `GET /services`: keep the object keyed by name, or return an array sorted by name? The name is
  in both the key and the value, and the key order changes between calls. Decide before the CLI
  depends on it.
- [ ] Read the port from an env var instead of hardcoding `:8080`.
- [ ] Remove the stale TODOs in `run()`: the server has timeouts, and register caps the body size.
- [ ] Client in `internal/svc`, the rest. `KeepRegistered` already does this:
  - It heartbeats at a quarter of `lease_duration_seconds`, read from each register and heartbeat
    response. TTL/4 (2.5 s) keeps the 1 s of slack the TTL was built with; TTL/3 doesn't.
  - Heartbeat 404 (the registry restarted, or the reaper removed the instance): register again.
  - Heartbeat 409 (the instance was deregistered): stop heartbeating, and don't register again.
    It's usually the service's own deregister racing its heartbeat loop, and registering again would
    bring a dying process back as Live for up to a TTL.
  - Unreachable or a 5xx: keep the same ID and retry at the next heartbeat. After a whole lease
    without a renewal the registration is gone, so the service exits and Docker restarts it
    (`restart: on-failure`). It also exits if it can't register at startup. Decided 2026-12-01:
    exit, rather than keep serving unregistered. The cost: a registry outage longer than a lease
    restarts video-receiver, which drops the drone's connection (see video-feed's open work).

  Still to do:
  - Tests for `internal/svc`. It has none; the behaviour above was checked by hand in compose.
  - On shutdown, stop the heartbeat loop before deregistering. A 2xx or a 404 from deregister both
    mean done. Needs a `Deregister` client and graceful shutdown in each service.
  - The client caches the last registry it saw. Once registered, a service adds its instance ID to
    its log lines.
- [ ] `lookup` and `list` return `down` instances until the next cleanup pass. Filter them out in
  `snapshot` (which covers both), let clients skip them, or delete an instance on deregister instead
  of marking it `down`. Deleting it also removes `Status`, `ErrInstanceDown` and the 409.
- [ ] `register`: accept a description. What if the name matches but the description doesn't?
- [ ] A malformed `instanceId` is logged at `Error` in deregister and the heartbeat. It's the
  client's bad input, not a registry failure, so log it at `Debug` or `Warn`.
- [ ] Test the 413: a register body over 4 KiB.
- [ ] Silence the registry's logs in tests: `go test` prints them with the results, about 200 KB a
  run, so failures are hard to find. A `TestMain` that calls
  `slog.SetDefault(slog.New(slog.DiscardHandler))` before `m.Run()` would do it.
- [ ] Read the service name with `svc.ServiceName()` and add it to the logger as `service.name`, as
  the other services do. The collector routes logs to `logs.<service>` by it.
- [ ] Constants are `SCREAMING_CASE` (`REGISTRY_UPDATE_LOOP`, `HEARTBEAT_INTERVAL` and `TTL` in
  `registry.go`), and Go uses `MixedCaps`.
- [ ] Later: cleanup is O(services × instances) per tick, so optimise it; gRPC; push deregistrations
  to the services that depend on the one that left (service lineage); a CLI that creates and
  registers test services.
