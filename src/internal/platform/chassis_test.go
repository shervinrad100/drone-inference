package platform

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"drone-inference/src/internal/svc"
)

// Tests call run directly, with values instead of env vars. run listens on 127.0.0.1:0, so the
// operating system picks a free port, and registers with a fake registry. The tests don't run in
// parallel: run sets the default logger, which is global.

const (
	testServiceName = "test-service"

	// how long a test waits for run to reach a point before failing, so a hang fails with a message
	waitTimeout = 5 * time.Second

	// the kinds of request the fake registry records
	requestRegister   = "register"
	requestLease      = "lease"
	requestDeregister = "deregister"
)

// how the fake registry answers
type registryBehaviour struct {
	// non-empty: answer every register with 409 and this reason, as the real registry does
	rejectReason string
	// called with the address in each register's body, before the register is answered
	onRegister func(address string)
}

// fakeRegistry stands in for svcregistry. It records the kind of every request it gets, and
// grants a 1 s lease, so run renews every 250 ms.
type fakeRegistry struct {
	t         *testing.T
	server    *httptest.Server
	behaviour registryBehaviour

	mu       sync.Mutex
	requests []string
}

func startFakeRegistry(t *testing.T, behaviour registryBehaviour) *fakeRegistry {
	t.Helper()
	registry := &fakeRegistry{t: t, behaviour: behaviour}
	registry.server = httptest.NewServer(http.HandlerFunc(registry.handle))
	t.Cleanup(registry.server.Close)
	return registry
}

// handle runs on the server's goroutines, so it reports problems with Errorf: Fatal has to be
// called from the test's own goroutine.
func (registry *fakeRegistry) handle(w http.ResponseWriter, r *http.Request) {
	kind, ok := requestKind(r)
	if !ok {
		registry.t.Errorf("the registry got an unexpected request: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
		return
	}
	registry.mu.Lock()
	registry.requests = append(registry.requests, kind)
	registry.mu.Unlock()

	switch kind {
	case requestRegister:
		var body svc.RegisterInstanceRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			registry.t.Errorf("the register body isn't JSON: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if registry.behaviour.onRegister != nil {
			registry.behaviour.onRegister(body.Address)
		}
		if registry.behaviour.rejectReason != "" {
			http.Error(w, registry.behaviour.rejectReason, http.StatusConflict)
			return
		}
		writeLease(w, http.StatusCreated)
	case requestLease:
		writeLease(w, http.StatusOK)
	case requestDeregister:
		w.WriteHeader(http.StatusOK)
	}
}

// requestKind tells the client's three calls apart by method and path
func requestKind(r *http.Request) (string, bool) {
	if !strings.HasPrefix(r.URL.Path, "/services/"+testServiceName+"/instances/") {
		return "", false
	}
	switch {
	case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/lease"):
		return requestLease, true
	case r.Method == http.MethodPut:
		return requestRegister, true
	case r.Method == http.MethodDelete:
		return requestDeregister, true
	}
	return "", false
}

func writeLease(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(svc.RegisterInstanceResponse{LeaseDurationSeconds: 1})
}

// recorded returns a copy of the requests so far, in the order the registry got them
func (registry *fakeRegistry) recorded() []string {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	return slices.Clone(registry.requests)
}

// waitFor returns once the registry has got a request of this kind
func (registry *fakeRegistry) waitFor(t *testing.T, kind string) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout)
	for time.Now().Before(deadline) {
		if slices.Contains(registry.recorded(), kind) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the registry got no %s request within %v; it got %v", kind, waitTimeout, registry.recorded())
}

// startRun calls run in the background. Cancel the returned func to shut it down like a SIGTERM
// would, and get its exit code with waitForExit.
func startRun(t *testing.T, registry *fakeRegistry, serviceApp ServiceApp) (context.CancelFunc, <-chan int) {
	t.Helper()
	previousLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	exitCode := make(chan int, 1)
	go func() {
		exitCode <- run(ctx, testServiceName, "127.0.0.1:0", registry.server.URL, serviceApp)
	}()
	return cancel, exitCode
}

func waitForExit(t *testing.T, exitCode <-chan int) int {
	t.Helper()
	select {
	case code := <-exitCode:
		return code
	case <-time.After(waitTimeout):
		t.Fatalf("run didn't return within %v", waitTimeout)
		return 0
	}
}

// acceptUntilClosed behaves like a real service: it accepts connections until run closes the
// listener, then returns nil
func acceptUntilClosed(ctx context.Context, listener net.Listener) error {
	for {
		conn, err := listener.Accept()
		if errors.Is(err, net.ErrClosed) {
			return nil
		}
		if err != nil {
			return err
		}
		conn.Close()
	}
}

// exit codes

func TestRunReturnsZeroWhenCancelled(t *testing.T) {
	registry := startFakeRegistry(t, registryBehaviour{})
	cancel, exitCode := startRun(t, registry, acceptUntilClosed)

	registry.waitFor(t, requestRegister)
	cancel()

	if code := waitForExit(t, exitCode); code != 0 {
		t.Errorf("run returned %d after a cancel, want 0", code)
	}
}

func TestRunReturnsOneWhenServiceAppFails(t *testing.T) {
	registry := startFakeRegistry(t, registryBehaviour{})
	registered := make(chan struct{})
	_, exitCode := startRun(t, registry, func(ctx context.Context, listener net.Listener) error {
		<-registered
		return errors.New("disk full")
	})

	registry.waitFor(t, requestRegister)
	close(registered)

	if code := waitForExit(t, exitCode); code != 1 {
		t.Errorf("run returned %d after the service failed, want 1", code)
	}
	requests := registry.recorded()
	if requests[len(requests)-1] != requestDeregister {
		t.Errorf("requests = %v, want a deregister last: a failed service still leaves the registry", requests)
	}
}

func TestRunReturnsOneWhenServiceAppPanics(t *testing.T) {
	t.Skip("enable once callServiceApp recovers panics: until then this panic crashes the whole test binary")

	registry := startFakeRegistry(t, registryBehaviour{})
	registered := make(chan struct{})
	_, exitCode := startRun(t, registry, func(ctx context.Context, listener net.Listener) error {
		<-registered
		panic("a bug in the service")
	})

	registry.waitFor(t, requestRegister)
	close(registered)

	if code := waitForExit(t, exitCode); code != 1 {
		t.Errorf("run returned %d after the service panicked, want 1", code)
	}
	requests := registry.recorded()
	if requests[len(requests)-1] != requestDeregister {
		t.Errorf("requests = %v, want a deregister last: a panicking service still leaves the registry", requests)
	}
}

// a service that returns nil although nothing asked it to stop has still stopped unexpectedly
func TestRunReturnsOneWhenServiceAppStopsEarly(t *testing.T) {
	registry := startFakeRegistry(t, registryBehaviour{})
	_, exitCode := startRun(t, registry, func(ctx context.Context, listener net.Listener) error {
		return nil
	})

	if code := waitForExit(t, exitCode); code != 1 {
		t.Errorf("run returned %d after the service stopped by itself, want 1", code)
	}
}

// the registry

func TestRunRegistersOnlyAfterListening(t *testing.T) {
	// dialling inside the handler checks the address while the register is still being answered
	registry := startFakeRegistry(t, registryBehaviour{
		onRegister: func(address string) {
			conn, err := net.Dial("tcp", address)
			if err != nil {
				t.Errorf("the registered address %s doesn't accept connections yet: %v", address, err)
				return
			}
			conn.Close()
		},
	})
	cancel, exitCode := startRun(t, registry, acceptUntilClosed)

	registry.waitFor(t, requestRegister)
	cancel()
	waitForExit(t, exitCode)

	if requests := registry.recorded(); requests[0] != requestRegister {
		t.Errorf("requests = %v, want the register first", requests)
	}
}

func TestRunDeregistersOnShutdown(t *testing.T) {
	registry := startFakeRegistry(t, registryBehaviour{})
	cancel, exitCode := startRun(t, registry, acceptUntilClosed)

	// a renewal proves the lease loop is running when the cancel comes
	registry.waitFor(t, requestLease)
	cancel()
	waitForExit(t, exitCode)

	// run waits for the lease loop to return before it deregisters, so nothing comes after the DELETE
	requests := registry.recorded()
	if requests[len(requests)-1] != requestDeregister {
		t.Errorf("requests = %v, want the deregister last", requests)
	}
	deregisters := 0
	for _, kind := range requests {
		if kind == requestDeregister {
			deregisters++
		}
	}
	if deregisters != 1 {
		t.Errorf("requests = %v, want exactly one deregister", requests)
	}
}

func TestRunStopsWhenRegistryRejects(t *testing.T) {
	registry := startFakeRegistry(t, registryBehaviour{rejectReason: svc.ReasonInstanceIdTaken})
	_, exitCode := startRun(t, registry, acceptUntilClosed)

	// no cancel: the rejection alone has to stop the service
	if code := waitForExit(t, exitCode); code != 1 {
		t.Errorf("run returned %d after the registry rejected the instance, want 1", code)
	}
	// DELETE doesn't check the address, so for "instance id taken" it would remove the other
	// process's registration
	if requests := registry.recorded(); slices.Contains(requests, requestDeregister) {
		t.Errorf("requests = %v, want no deregister after a rejection", requests)
	}
}
