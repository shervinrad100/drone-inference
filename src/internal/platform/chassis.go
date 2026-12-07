package platform

import (
	"context"
	"drone-inference/src/internal/svc"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"
	"uuid"
)

// how long the deregister on shutdown may take; docker stop allows 10 s for the whole shutdown
const deregisterTimeout = 3 * time.Second

// ServiceApp is a service's own job. Run calls it once, with a listener already open on the address
// the instance registers. It must return when ctx is cancelled or the listener is closed (Accept
// then returns net.ErrClosed): nil for a clean stop, an error for a failure.
type ServiceApp func(ctx context.Context, listener net.Listener) error

// Run is the shell, the only part that touches the process: it reads the config from env vars,
// turns SIGINT and SIGTERM into a cancelled context, and exits with run's code. It never returns.
func Run(serviceApp ServiceApp) {
	// read env vars
	serviceName, err := ServiceName()
	if err != nil {
		NewLogger().Error("this service needs a name", "err", err)
		os.Exit(1)
	}
	slog.SetDefault(NewLogger("service.name", serviceName))

	address, err := ContainerAddress()
	if err != nil {
		slog.Error("failed to read container address", "err", err)
		os.Exit(1)
	}

	registryURL, err := RegistryURL()
	if err != nil {
		slog.Error("failed to read the registry URL", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// os.Exit skips deferred calls, so anything that has to happen before the exit belongs in run
	os.Exit(run(ctx, serviceName, address, registryURL, serviceApp))
}

// run serves serviceApp and keeps the instance registered until ctx is cancelled, the service
// returns, or the registration ends with an error. Then it shuts down in order. It returns 0 only
// when ctx was cancelled and serviceApp returned nil.
func run(ctx context.Context, serviceName, address, registryURL string, serviceApp ServiceApp) int {
	instanceId := uuid.New()
	slog.SetDefault(NewLogger("service.name", serviceName, "service.instance.id", instanceId.String()))

	listener, err := net.Listen("tcp", address)
	if err != nil {
		slog.Error("failed to listen", "address", address, "err", err)
		return 1
	}

	serviceDone := make(chan error, 1)
	go func() {
		serviceDone <- callServiceApp(ctx, listener, serviceApp)
	}()

	registrationCtx, cancelRegistration := context.WithCancel(ctx)
	instance := svc.Instance{ID: instanceId, Address: listener.Addr().String()}
	registrationDone := make(chan error, 1)
	go func() {
		registrationDone <- instance.RegisterInstance(registrationCtx, registryURL, serviceName)
	}()

	var serviceErr, registrationErr error
	serviceReturned, registrationReturned := false, false
	select {
	case <-ctx.Done():
	case serviceErr = <-serviceDone:
		serviceReturned = true
	case registrationErr = <-registrationDone:
		registrationReturned = true
	}
	slog.Info("shutting down")

	// a. stop renewing and wait for the loop to return, so a late renewal can't register the instance again after the deregister
	cancelRegistration()
	if !registrationReturned {
		registrationErr = <-registrationDone
	}

	// b. deregister, so the registry stops handing this instance out.
	if registrationErr == nil {
		deregisterCtx, cancelDeregister := context.WithTimeout(context.Background(), deregisterTimeout)
		err := instance.DeregisterInstance(deregisterCtx, registryURL, serviceName)
		cancelDeregister()
		if err != nil {
			slog.Warn("failed to deregister, the registry drops this instance when its lease runs out", "err", err)
		}
	}

	// c. stop accepting: Accept returns net.ErrClosed, which tells serviceApp to return
	listener.Close()

	// d. wait for the service
	if !serviceReturned {
		serviceErr = <-serviceDone
	}

	// e. the exit code
	if registrationErr != nil {
		slog.Error("registration ended, stopping the service", "err", registrationErr)
	}
	if serviceErr != nil {
		slog.Error("service failed", "err", serviceErr)
		return 1
	}
	if ctx.Err() == nil {
		if registrationErr == nil {
			slog.Error("service returned before shutdown was requested")
		}
		return 1
	}
	return 0
}

// callServiceApp calls serviceApp and turns a panic into an error, so run can still clean up and
// return 1. It only catches panics in this goroutine, not in goroutines serviceApp starts.
func callServiceApp(ctx context.Context, listener net.Listener, serviceApp ServiceApp) (err error) {
	// TODO a deferred func that calls recover() and, if there was a panic, sets err. A deferred
	// function can change a named result like err.
	return serviceApp(ctx, listener)
}
