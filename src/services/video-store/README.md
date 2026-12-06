# video-store

The raw video archive in the design: it keeps the footage for reviewing missed detections and,
later, for the offline model-improvement system.

## What it does today

- `main` is empty, so the container exits as soon as it starts. It's waiting for `platform.Run`:
  video-store is the first service that will run on it and register with svcregistry (see
  [platform](../../internal/platform/README.md)).
- `StorageDestination.Write` is a placeholder sink that prints the byte count with `fmt.Printf`.
  Nothing calls it yet.

## Running it

| Env var | What it sets | In compose |
|---|---|---|
| `LISTEN_PORT` | The port it will listen on and register | `8080` |
| `REGISTRY_URL` | The registry's base URL | `http://svcregistry:8080` |

`LOG_LEVEL` sets the log level (compose: `WARN`). `OTEL_SERVICE_NAME` sets `service.name` on its log
lines (compose: `video-store`). Nothing reads these yet: `platform.Run` will, and it will stop the
service at startup if any of them is missing or invalid. Its Dockerfile sets `ADVERTISE_IP`, the IP
it will register.

## Code

All of it is in `videoStore.go`.

## Open work

- [ ] Run on `platform.Run` once it exists, with a function that accepts connections and reads frames
  with `video.ReadFrame` into `StorageDestination`. The "done when" checks are in
  [platform's README](../../internal/platform/README.md).
- [ ] Design the API in layers: primitive calls, then low-level, then high-level calls built from
  them.
- [ ] Assemble the frames into a video and save it to a file.
- [ ] `Write` uses `fmt.Printf` for every frame, ignoring `LOG_LEVEL`, and its plain-text line breaks
  the JSON log stream on stdout. Use the logger.
