# svcregistry

Service discovery, built by hand as a learning exercise. It's a phone book, not a proxy: services
register their address under an ID they choose and then renew a lease as their heartbeat, and a client
looks up an address and then connects directly, so the registry stays off the data path.

## What it does today

| Part | Where | State |
|---|---|---|
| Registry logic | `registry.go` | Done and tested |
| HTTP server | `handlers.go` (routes and handlers), `main.go` (startup and shutdown) | All five endpoints work and are tested. It shuts down gracefully |
| Client (`RegisterInstance`, `DeregisterInstance`, `FindService`) | [`internal/svc/client.go`](../../internal/svc/client.go) | A service picks its instance ID with `uuid.New()` at startup and, once it's listening, runs `instance.RegisterInstance(registryURL, serviceName)` in a goroutine: it registers the instance, then renews its lease every quarter lease, and registers it again if a renewal finds the registry has forgotten it. `FindService` looks a service up and returns only its live instances, or `ErrServiceNotRegistered` when there are none. The client takes the registry URL as an argument and never reads env vars: [`internal/platform/config.go`](../../internal/platform/config.go) reads `REGISTRY_URL` (compose: `http://svcregistry:8080`) and the address to register, `ADVERTISE_IP:LISTEN_PORT`. Each Dockerfile's `ENTRYPOINT` sets `ADVERTISE_IP` to the container's IP with `hostname -i`. No service calls the client yet: `platform.Run` will (see [its README](../../internal/platform/README.md)). No unit tests yet. The types and the name and address rules live in [`api.go`](../../internal/svc/api.go), so the server and client share them |
| Deployment | `Dockerfile` | The `svcregistry` service in `docker-compose.yml`, on port 8080 inside the compose network |

## How the registry works

- Each instance chooses its own ID (a UUID) at startup and keeps it for its whole life. IDs are
  unique within a service; the same ID in another service is a different instance.
- Registering and renewing are separate calls, so each does one thing.
- `register` adds an instance. It checks the address is `ip:port` with `svc.ValidAddress`.
  Hostnames are rejected: replicas of one compose service share a DNS name, so they'd register the
  same address and replace each other. It also checks the name passes `svc.ValidServiceName`
  (lowercase letters, digits and `-`, at most 63 characters, the same rule every service checks its
  own name against) and that the ID isn't the zero UUID. Then:
  - A new ID creates the instance. If another instance of that service is already at the same
    address, it's replaced: an address only registers under a new ID after a restart, so the old
    entry is stale.
  - A known ID with the same address is rejected (`ErrInstanceAlreadyRegistered`), and nothing
    changes. It's usually a register retried after its response was lost, so the client treats it
    as registered and renews. It isn't merged with `ErrInstanceIdTaken`, because that one is a bug
    and the client stops on it.
  - A known ID with a different address is rejected (`ErrInstanceIdTaken`), and the instance that
    has it keeps it. A random UUID doesn't collide by chance, so this means a bug, such as an ID
    that's hard-coded or copied between replicas.
  - A known ID marked `down` is rejected (`ErrInstanceDown`) until cleanup removes it.
- `renew` is the heartbeat: it moves `lastSeen`.
  - A `down` instance is rejected (`ErrInstanceDown`), so a heartbeat racing the instance's own
    deregister can't bring it back. That only lasts until cleanup removes the instance (at most
    1 s): after that the ID is unknown, so a service must stop heartbeating before it deregisters.
  - An unknown service or instance (`ErrServiceNotFound`, `ErrInstanceNotFound`) means the registry
    restarted or cleanup removed the instance. The client then registers it again, under the same ID.
- `lookup` and `list` return snapshots: copies the caller can't use to change the registry.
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
| `PUT` | `/services/{serviceName}/instances/{instanceId}` | `register` | **201** with the instance, its lease and a `Location` header |
| `PUT` | `/services/{serviceName}/instances/{instanceId}/lease` | `renew` (the heartbeat) | **200** with the instance and its lease |
| `GET` | `/services` | `list` | **200** with every service, keyed by name |
| `GET` | `/services/{serviceName}` | `lookup` | **200** with the service and all its instances |
| `DELETE` | `/services/{serviceName}/instances/{instanceId}` | `deregister` | **200** with the instance, now `down` |

The register PUT takes `{"address": "ip:port"}`; the lease PUT takes no body. The service name and
the instance ID come from the path. Both answer with the instance and its lease:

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
| **400** | Register: malformed JSON, an unknown field, a wrong type, or an invalid address or service name (a missing address counts as invalid). Register, lease and deregister: an `instanceId` that isn't a UUID, and for register, the zero UUID |
| **404** | Lease, lookup and deregister: the service or instance isn't registered. It never was, it expired, or cleanup removed it. A name that fails `svc.ValidServiceName` can't be registered, so it's a 404 too. For the lease, it tells the client to register again |
| **409** | Register: the ID is already registered at this address (`instance already registered`), the instance is marked `down` (`instance down`), or the ID is registered at another address (`instance id taken`). Lease: the instance is marked `down` |
| **413** | A register body over 4 KiB |

Errors are plain text from `http.Error`. Every 400 says only `bad request`. Each 409 says why, with
a reason from the `svc.Reason…` constants in [`api.go`](../../internal/svc/api.go): the client tells
the 409s apart by that text.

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
  access (run it with `-race`). For `register`: a new ID is created under that ID, the same ID in
  another service is another instance, the zero UUID is rejected, registering a known ID again at
  the same address, a `down` instance and an ID claimed from another address each get their error
  without changing the stored instance (not even `lastSeen`). For `renew`: it
  moves `lastSeen` and nothing else, a `down` instance is rejected, an unknown service or instance
  is not found, and an instance the monitor expired is not found and can register again.
- `handlers_test.go`: every handler, through the router. Each test checks the status code, and the
  success tests also check the JSON body:
  - register: 201 with the instance under the ID from the path, the lease and a `Location` header.
    An ID already registered at the same address, a `down` instance, or an ID taken at another
    address gets 409 with its reason. An unknown field, a wrong type, a missing or hostname address,
    or a malformed or zero ID gets 400, and registers nothing.
  - lease: 200 with the instance and the lease, and `lastSeen` moves (under `synctest`). An unknown
    service or instance gets 404, a `down` instance 409, and a malformed ID 400.
  - lookup: 200 with only that service's instances; an unregistered or invalid name gets 404.
  - list: 200 with every service, and `{}` for an empty registry.
  - deregister: 200, and the instance's next heartbeat is rejected while other instances' heartbeats
    still succeed. An unknown service, an unknown instance or another service's instance gets 404,
    and a malformed ID gets 400.
- `registry_performance_test.go` (build tag `performance`, about 20 s): benchmarks for `cleanup`,
  renewing (`BenchmarkRenew`) and registering new IDs (`BenchmarkRegister`), memory per instance,
  and a stall test. The stall test holds the write lock for 6, 9 and 12 s, standing in for a log
  write stuck on a full stdout pipe, and counts the live instances the registry drops (a heartbeat
  that finds its instance gone). The file's header explains how to run it on a Raspberry Pi.

## Open work

- [ ] Errors: keep plain text, or return JSON `{"error": "..."}` that names the bad field? The client
  already parses the 409 reasons (shared as `svc.Reason…` constants), so JSON would change both.
  Notes for it:
  - One function that maps the registry's errors to status codes, instead of a `switch` in each
    handler.
  - Classify decode errors so the 400 says what's wrong: `errors.Is(err, json.ErrUnknownName)` →
    "unknown field"; a `*json.SemanticError` → name the field from its `JSONPointer`; anything else →
    "malformed JSON".
  - A `Validate() error` method on `svc.RegisterInstanceRequest`, so the handler's required-field
    checks sit next to the type. `register` keeps its own checks, because it can't trust callers.
- [ ] `GET /services`: keep the object keyed by name, or return an array sorted by name? The name is
  in both the key and the value, and the key order changes between calls. Decide before the CLI
  depends on it.
- [ ] Read the port from an env var instead of hardcoding `:8080`.
- [ ] Client in `internal/svc`, the rest. Instances choose their own IDs: with registry-assigned IDs,
  registering again gave an instance a new ID, so the copy in `main` went stale and the ID couldn't
  be OTel's `service.instance.id`. `RegisterInstance` does this:
  - It registers straight away, and retries every second until the registry answers. After that it
    renews every quarter of `lease_duration_seconds`, read from each response. TTL/4 (2.5 s) keeps
    the 1 s of slack the TTL was built with; TTL/3 doesn't.
  - A 404 on a renewal means the registry restarted or cleanup removed the instance: it logs a
    warning and registers again straight away, under the same ID.
  - A 409 `instance already registered` on a register (`svc.ErrInstanceAlreadyRegistered`) means an
    earlier register got through but its response was lost: it renews straight away for the lease.
  - Any other 409 (`svc.ErrInstanceRejected`, with the registry's reason): stop and return the
    error. Either the instance was deregistered, usually its own deregister racing the loop, and
    registering again would bring a dying process back as Live for up to a TTL. Or another process
    has the ID, which is a bug to fix, not to hide by picking a new ID.
  - Unreachable or a 5xx: retry at the next renewal, for as long as it takes. Past a whole lease it
    logs an Error. It doesn't exit: the restarted service couldn't register either, and restarting
    video-receiver drops the drone's connection. It doesn't exit at startup either: a service serves
    while it waits for the registry.

  Still to do:
  - Services use the client through `platform.Run`, which isn't built yet. Its README has the
    steps, including the shutdown order: stop the `RegisterInstance` loop before deregistering, or a
    late renewal is not found once cleanup has removed the instance, and the client registers it
    again. A 2xx or a 404 from
    deregister both mean done.
  - Tests for `internal/svc`. It has none; the behaviour above was checked with throwaway tests
    against the real handler.
- [ ] `lookup` and `list` return `down` instances until the next cleanup pass. `svc.FindService`
  skips them, so services never get one, but `GET` callers like a future CLI still do. Filter them
  out in `snapshot` (which covers both) if that matters. Deleting an instance on deregister
  instead of marking it `down` would let a late renewal be not found and register it again straight
  away, so it needs the loop stopped first.
- [ ] `register`: accept a description. What if the name matches but the description doesn't?
- [ ] A malformed `instanceId` is logged at `Error` in register, lease and deregister. It's the client's bad
  input, not a registry failure, so log it at `Debug` or `Warn`.
- [ ] Test the 413: a register body over 4 KiB.
- [ ] Silence the registry's logs in tests: `go test` prints them with the results, about 200 KB a
  run, so failures are hard to find. A `TestMain` that calls
  `slog.SetDefault(slog.New(slog.DiscardHandler))` before `m.Run()` would do it.
- [ ] Read the service name with `platform.ServiceName()` and add it to the logger as `service.name`, as
  the other services do. The collector routes logs to `logs.<service>` by it.
- [ ] Constants are `SCREAMING_CASE` (`REGISTRY_UPDATE_LOOP`, `HEARTBEAT_INTERVAL` and `TTL` in
  `registry.go`), and Go uses `MixedCaps`.
- [ ] Later: cleanup is O(services × instances) per tick, so optimise it; gRPC; push deregistrations
  to the services that depend on the one that left (service lineage); a client-side cache of
  lookups; a CLI that creates and registers test services.
