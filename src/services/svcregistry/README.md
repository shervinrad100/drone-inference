# svcregistry

Service discovery, built by hand as a learning exercise. It's a phone book, not a proxy: services
register their address and send heartbeats, and a client looks up an address and then connects
directly, so the registry stays off the data path.

## What it does today

| Part | Where | State |
|---|---|---|
| Registry logic | `registry.go` | Done and tested |
| HTTP server | `main.go` | Register works and shuts down gracefully. The other four handlers return 500 "not implemented yet" |
| Client (`RegisterService`, `Heartbeat`) | [`internal/svc`](../../internal/svc/service.go) | Empty stubs. The register body type, `RegisterInstanceRequest`, lives there so the server and client share it |
| Deployment | `Dockerfile` | `# TODO`; not in `docker-compose.yml` |

## How the registry works

- `register` checks the address is `host:port` and the name passes `svc.ValidServiceName`
  (lowercase letters, digits and `-`, at most 63 characters, the same rule every service checks its
  own name against), then gives the instance a new UUID. If an instance of that service is already
  at the same address, it's replaced: an address only registers again after a restart, so the old
  entry is stale.
- `lookup` and `list` return snapshots: copies the caller can't use to change the registry.
- `renewLease` is the heartbeat. It updates `lastSeen`, and rejects an instance marked `down`, which
  must register again.
- `deregister` marks an instance `down`, so a service can shut down gracefully.
- `monitor` runs `cleanup` every second. Cleanup removes instances past the TTL or marked `down`,
  then any service with no instances left.
- One `sync.RWMutex` guards the map: lookups share it, and writes and cleanup take it alone.

Timings, from `internal/svc`: a heartbeat every 3 s, and a TTL of 3 heartbeats + 1 s = 10 s. With
cleanup every second, an instance that stops heartbeating is removed 10–11 s after its last
heartbeat. A `down` instance still shows up in `lookup` until the next cleanup.

## HTTP API

The server listens on `:8080`, hardcoded for now. It has read, write and idle timeouts, so a slow
client can't hold a connection open forever.

| Method | Path | Calls | State |
|---|---|---|---|
| `POST` | `/services/{serviceId}/instances` | `register` | Done |
| `GET` | `/services` | `list` | 500 |
| `GET` | `/services/{serviceId}` | `lookup` | 500 |
| `DELETE` | `/services/{serviceId}/instances/{instanceId}` | `deregister` | 500 |
| `PUT` | `/services/{serviceId}/instances/{instanceId}/lease` | `renewLease` (the heartbeat) | 500 |

Register takes `{"address": "host:port"}`. The service name comes from the path, not the body.

- **201** with the new instance as JSON, and a `Location` header pointing at it.
- **400** for malformed JSON, an unknown field, a wrong type, or an invalid address or service name.
  A missing address counts as invalid.
- **413** if the body is over 4 KiB.

Errors are plain text from `http.Error`, and every 400 says only `bad request`.

On SIGINT or SIGTERM (`docker stop` sends SIGTERM), the server stops accepting connections, gives
in-flight requests up to 5 s to finish, and waits for the cleanup loop to stop. If the server
can't start, for example because the port is taken, it stops the cleanup loop and exits with
status 1.

## Tests

From `src/`:

```bash
go test -race ./services/svcregistry/
go test -tags performance -run 'Memory|Stall' -bench . -benchmem -v ./services/svcregistry
```

- `registry_test.go`: every registry method, the TTL boundary, the monitor loop, and concurrent
  access (run it with `-race`).
- `main_test.go`: the register handler. A valid request gets 201 and an instance; an unknown field,
  a wrong type or a missing address gets 400.
- `registry_performance_test.go` (build tag `performance`, about 20 s): benchmarks for `cleanup`,
  `renewLease` and `register`, memory per instance, and a stall test. The stall test holds the write
  lock for 6, 9 and 12 s, standing in for a log write stuck on a full stdout pipe, and counts the
  live instances the registry drops. The file's header explains how to run it on a Raspberry Pi.

## Open work

- [ ] Implement `getServices`, `getServiceById`, `deregisterInstance` and `renewLease`. The plan in
  `internal/svc`: map `ErrServiceNotFound` and `ErrInstanceNotFound` to 404 in one function, and
  parse `instanceId` with `uuid.Parse` (400 if it fails) before calling the registry.
- [ ] What does a heartbeat for a `down` instance (`ErrInstanceDown`) return? The client needs to
  tell it apart from other errors so it registers again.
- [ ] Errors: keep plain text, or return JSON `{"error": "..."}` that names the bad field, as planned
  in `internal/svc`? Pick one before the client has to parse them.
- [ ] Read the port from an env var instead of hardcoding `:8080`.
- [ ] Remove the stale TODOs in `run()`: the server has timeouts, and register caps the body size.
- [ ] A Dockerfile (it's `# TODO` now) and a compose service.
- [ ] Client in `internal/svc`: `RegisterService` and `Heartbeat`. If the registry answers 404 (the
  reaper removed the instance), register again. If it's unreachable or returns a 5xx, keep the same ID
  and retry with backoff. The client caches the last registry it saw. Once registered, a service
  adds its instance ID to its log lines.
- [ ] Where does a service's advertised address come from: Docker, or an env var?
- [ ] `lookup` returns `down` instances until the next cleanup pass. Filter them out on read, or let
  clients skip them.
- [ ] `register`: accept a description. What if the name matches but the description doesn't?
- [ ] `renewLease`: does it need to return the instance, or just an error?
- [ ] Read the service name with `svc.ServiceName()` and add it to the logger as `service.name`, as
  the other services do. The collector routes logs to `logs.<service>` by it.
- [ ] Constants are `SCREAMING_CASE` (`REGISTRY_UPDATE_LOOP` here, `HEARTBEAT_INTERVAL` and `TTL` in
  `internal/svc`), and Go uses `MixedCaps`.
- [ ] Later: cleanup is O(services × instances) per tick, so optimise it; gRPC; push deregistrations
  to the services that depend on the one that left (service lineage); a CLI that creates and
  registers test services.
