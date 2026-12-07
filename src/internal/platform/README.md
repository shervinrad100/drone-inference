# platform

The chassis every service is built on: everything a service's `main` needs that isn't the service's
own job. A service's `main` is one call, `platform.Run`, which hands the service a listener and
takes care of config, logging, registering and shutting down. No service calls it yet (see open
work).

## What's here

| File | What it has |
|---|---|
| `logger.go` | `NewLogger(withAttrs...)`: JSON logs on stdout, with the level from `LOG_LEVEL` |
| `config.go` | The env vars a service reads at startup, each one validated: `ServiceName()` (`OTEL_SERVICE_NAME`), `ContainerAddress()` (`ADVERTISE_IP:LISTEN_PORT`) and `RegistryURL()` (`REGISTRY_URL`). No other package in `internal/` reads env vars, apart from `NewLogger` reading `LOG_LEVEL` |
| `chassis.go` | `Run(serviceApp)` and the `ServiceApp` type, the service's own job. `Run` reads the config and the signals, then calls `run`, which holds the whole lifecycle and takes the config as arguments |
| `chassis_test.go` | Tests for `run` against an `httptest` fake registry that records each register, lease and deregister. Run them with `go test -race ./internal/platform/` |

It builds on [`internal/svc`](../svc/), the service registry's API:

| File | What it has |
|---|---|
| `svc/api.go` | The JSON types (`Instance`, `Service`, and the PUT's request and response) and the rules for valid names and addresses. The client and [svcregistry](../../services/svcregistry/README.md) share them |
| `svc/client.go` | The HTTP calls. `instance.RegisterInstance` registers the instance, then renews its lease until the registry rejects it. `instance.DeregisterInstance` marks it down, and `FindService` returns a service's live instances. They take the registry URL as an argument and never read env vars |

Imports go one way: services → `platform` → `svc`, and svcregistry → `svc`. `svc` imports nothing
from this repo, so `platform` can use it without an import cycle.

## How `Run` works

A service's `main` looks like this:

```go
func main() {
	platform.Run(func(ctx context.Context, listener net.Listener) error {
		// the service's own job: accept connections until the listener is closed, read frames
	})
}
```

What `Run` does:
1. **Reads the config** with `ServiceName()`, `ContainerAddress()` and `RegistryURL()`. On an error,
   it logs and exits 1.
2. **Sets up the instance's identity.** It picks the instance ID with `uuid.New()`, then sets the
   default logger with `service.name` and `service.instance.id`.
3. **Listens, then registers.** It opens the listener first, so the registry never hands out an address
   that refuses connections. Then it starts `RegisterInstance` in a goroutine. If that returns, the
   registry rejected the instance, so `Run` shuts down.
4. **Calls the service's function** with a context from `signal.NotifyContext`, which is cancelled on
   SIGTERM or SIGINT.
5. **Shuts down in this order.** This happens on SIGTERM, a rejection, the function returning, or the
   function panicking:
   1. Stop `RegisterInstance`, and wait until it has stopped. Otherwise a late PUT can register the
      instance again after the registry's cleanup has removed it.
   2. Call `DeregisterInstance`.
   3. Close the listener. Accept loops already return on `net.ErrClosed`.
   4. Wait for the function to return, then exit 0, or 1 if anything failed.

`recover` only catches a panic in the function's own goroutine. Two failures still kill the process
without deregistering: a panic in a goroutine the function started (such as one per connection), and a
fatal Go error. In both cases, the instance's lease expiring removes it from the registry.

## Open work

- [x] **Design what the service's function receives:** `ServiceApp`, which gets a context and a
  listener.
- [x] **Add context to `RegisterInstance`.** Its waits are a `select` on `ctx.Done()` and a timer,
  its requests carry the context, and it returns nil when the context is cancelled.
- [x] **Write `run`** in `chassis.go`: an unexported `run(…)` that holds the lifecycle and takes the
  config values as arguments, so tests don't need env vars, and `Run`, which reads the env, makes the
  signal context and calls `os.Exit(run(…))`.
- [x] **Test `run`** against an `httptest` fake registry. The tests check that it registers only after
  listening, deregisters when the function returns or fails and when the context is cancelled, sends
  no PUT after the DELETE, and stops without deregistering when the registry answers 409.
- [ ] **Recover panics in `callServiceApp`**, then delete the `t.Skip` in
  `TestRunReturnsOneWhenServiceAppPanics`.
- [ ] **Make video-store the first service.**
  - `serveVideoStore` accepts connections and closes them. `main` still has to call
    `platform.Run(serveVideoStore)`. Reading frames into `StorageDestination` can come later.
  - Its config is already in place: compose sets `OTEL_SERVICE_NAME`, `REGISTRY_URL` and
    `LISTEN_PORT`, and its Dockerfile sets `ADVERTISE_IP`.
  - Done when all of these hold:
    - **It registers:** after `docker compose up --build svcregistry video-store`, running
      `docker compose exec svcregistry wget -qO- http://localhost:8080/services` shows one live
      video-store instance, and its ID matches `service.instance.id` on video-store's log lines.
    - **It deregisters on stop:** after `docker compose stop video-store`, the instance is gone
      straight away, not after the 10 s lease.
    - **The lease covers a kill:** after `docker compose kill video-store`, the instance is gone once
      the lease expires.
    - **It survives a registry restart:** after `docker compose restart svcregistry`, video-store is
      back within one lease, under the same ID.
- [ ] **Give the service's function a way to call `FindService`** once a service needs to look
  another up. It's also the place to stop passing `registryURL` around (see the TODO at the top of
  `svc/client.go`).
- [ ] **Unexport the config readers** (`ServiceName`, `ContainerAddress` and `RegistryURL`) once every
  service uses `Run`, so that only `Run` reads config.
