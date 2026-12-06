package svc

// Client side of the service registry: the HTTP calls a service makes to register itself, keep its
// lease alive, look other services up and deregister on shutdown. It never reads env vars: the
// caller passes the registry's base URL in (platform.RegistryURL reads it from REGISTRY_URL).

// TODO I don't like how we are passing in registryURL into the functions. Let's abstract that away

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"uuid"
)

var (
	ErrInstanceNotFound = errors.New("instance not found in registry")
	ErrInstanceRejected = errors.New("service registry rejected this instance")
	// a register found this instance already registered at its address, usually because an earlier
	// register's response was lost; the instance is registered, so it isn't a rejection
	ErrInstanceAlreadyRegistered = errors.New("instance already registered")
	// the registry has no live instance of the service; not to be confused with
	// platform.ErrServiceNameNotFound, which is about OTEL_SERVICE_NAME
	ErrServiceNotRegistered = errors.New("service not registered")
)

// one client for every call; an http.Client is safe for concurrent use
var httpClient = &http.Client{Timeout: 10 * time.Second}

// until the registry first answers, the client doesn't know the lease, so it retries at this pace
const registerRetryInterval = time.Second

// registerInstance sends the registry this instance's address under its ID. The registry answers
// 201 when it registered the instance. ErrInstanceAlreadyRegistered means it already was, at this
// address: an earlier register got through, but its response was lost.
func registerInstance(registryURL, serviceName string, instanceId uuid.UUID, address string) (RegisterInstanceResponse, error) {
	endpoint, err := url.JoinPath(registryURL, "services", serviceName, "instances", instanceId.String())
	if err != nil {
		return RegisterInstanceResponse{}, fmt.Errorf("failed to build register URL: %w", err)
	}
	body, err := json.Marshal(RegisterInstanceRequest{Address: address}) // TODO
	if err != nil {
		return RegisterInstanceResponse{}, fmt.Errorf("failed to marshal request: %w", err)
	}
	req, err := http.NewRequest(http.MethodPut, endpoint, bytes.NewReader(body))
	if err != nil {
		return RegisterInstanceResponse{}, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return RegisterInstanceResponse{}, fmt.Errorf("failed to execute request: %w", err)
	}
	defer resp.Body.Close()
	return readRegistration(resp)
}

// renewLease sends this instance's heartbeat. ErrInstanceNotFound means the registry has forgotten
// the instance (it restarted, or cleanup removed it), so it has to register again.
func renewLease(registryURL, serviceName string, instanceId uuid.UUID) (RegisterInstanceResponse, error) {
	endpoint, err := url.JoinPath(registryURL, "services", serviceName, "instances", instanceId.String(), "lease")
	if err != nil {
		return RegisterInstanceResponse{}, fmt.Errorf("failed to build renew URL: %w", err)
	}
	req, err := http.NewRequest(http.MethodPut, endpoint, nil)
	if err != nil {
		return RegisterInstanceResponse{}, fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return RegisterInstanceResponse{}, fmt.Errorf("failed to execute request: %w", err)
	}
	defer resp.Body.Close()
	return readRegistration(resp)
}

// readRegistration turns the registry's answer to a register or a renewal into the instance and its
// lease, or an error to check with errors.Is: ErrInstanceNotFound, ErrInstanceAlreadyRegistered or
// ErrInstanceRejected.
func readRegistration(resp *http.Response) (RegisterInstanceResponse, error) {
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated:
	case http.StatusNotFound:
		return RegisterInstanceResponse{}, ErrInstanceNotFound
	case http.StatusConflict:
		// the registry's plain-text reason says which conflict it is (see the Reason constants in api.go)
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		reason := strings.TrimSpace(string(body))
		if reason == ReasonInstanceAlreadyRegistered {
			return RegisterInstanceResponse{}, ErrInstanceAlreadyRegistered
		}
		return RegisterInstanceResponse{}, fmt.Errorf("%w: %s", ErrInstanceRejected, reason)
	default:
		return RegisterInstanceResponse{}, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	var registration RegisterInstanceResponse
	if err := json.NewDecoder(resp.Body).Decode(&registration); err != nil {
		return RegisterInstanceResponse{}, fmt.Errorf("failed to unmarshal response: %w", err)
	}
	return registration, nil
}

// RegisterInstance blocks, keeping this instance registered under instanceId for as long as the
// service runs. It registers the instance, then renews its lease every quarter lease. If a renewal
// finds the registry has forgotten the instance (it restarted, or cleanup removed it), it registers
// it again straight away, under the same ID.
//
// It never gives up while the registry is unreachable. It returns only if the registry rejects the
// instance (ErrInstanceRejected: the ID was deregistered, or another process has it) or sends an
// invalid lease.
func (instance Instance) RegisterInstance(registryURL, serviceName string) error {
	// TODO add context
	// context will be cancelled by DeregisterInstance, usage: defer DeregisterInstance(ctx)

	var lease time.Duration // unknown until the registry first answers
	var lastRenewed time.Time
	registered := false
	for {
		var registration RegisterInstanceResponse
		var err error
		if registered {
			registration, err = renewLease(registryURL, serviceName, instance.ID)
		} else {
			registration, err = registerInstance(registryURL, serviceName, instance.ID, instance.Address)
		}

		switch {
		case err == nil:
			if !registered {
				slog.Info("registered with the service registry", "advertised.address", instance.Address)
				registered = true
			}
			lease = time.Duration(registration.LeaseDurationSeconds) * time.Second
			if lease <= 0 {
				return fmt.Errorf("registry returned a lease of %v", lease)
			}
			lastRenewed = time.Now()

		// only a renewal can be not found; on a register it falls through to an unexpected error
		case registered && errors.Is(err, ErrInstanceNotFound):
			slog.Warn("service registry had dropped this instance, registering it again", "advertised.address", instance.Address)
			registered = false
			continue

		// an earlier register got through but its response was lost: renew straight away for the lease
		case !registered && errors.Is(err, ErrInstanceAlreadyRegistered):
			slog.Info("already registered with the service registry", "advertised.address", instance.Address)
			registered = true
			continue

		case errors.Is(err, ErrInstanceRejected):
			slog.Error("service registry rejected this instance, stopping", "err", err)
			return err

		case lastRenewed.IsZero(): // TODO when will we get this branch?
			slog.Warn("failed to register with the service registry, retrying", "err", err)

		default:
			// registry unreachable: keep trying, exiting would not help since a restart can't register either
			sinceRenewal := time.Since(lastRenewed)
			if sinceRenewal >= lease {
				slog.Error("lease expired without renewal, registry has likely dropped this instance; retrying",
					"lease.since_renewal_ms", sinceRenewal.Milliseconds(), "err", err)
			} else {
				slog.Warn("lease renewal failed, retrying", "err", err)
			}
		}

		if lastRenewed.IsZero() {
			time.Sleep(registerRetryInterval)
		} else {
			time.Sleep(lease / 4)
		}
	}
}

// handles the netwok calls by sending a deregister request to the registry
func (instance Instance) DeregisterInstance(registryURL, serviceName string) error {
	endpoint, err := url.JoinPath(registryURL, "services", serviceName, "instances", instance.ID.String())
	if err != nil {
		return fmt.Errorf("failed to build deregister URL: %w", err)
	}
	req, err := http.NewRequest(http.MethodDelete, endpoint, nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to make request: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return ErrInstanceNotFound
	default:
		return fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	return nil
}

// Asks the registry for a service's live instances, so the caller can connect to one of
// them directly. Instances marked down (deregistered, waiting for the registry's next cleanup) are
// left out. It returns ErrServiceNotRegistered if the registry has no live instance of the service.
func FindService(registryURL, serviceName string) (Service, error) {
	endpoint, err := url.JoinPath(registryURL, "services", serviceName)
	if err != nil {
		return Service{}, fmt.Errorf("failed to build lookup URL: %w", err)
	}
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return Service{}, fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return Service{}, fmt.Errorf("failed to execute request: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return Service{}, fmt.Errorf("%w: %s", ErrServiceNotRegistered, serviceName)
	default:
		return Service{}, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	var service Service
	if err := json.NewDecoder(resp.Body).Decode(&service); err != nil {
		return Service{}, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	// a deregistered instance stays in the registry until the next cleanup: don't hand it out
	service.Instances = slices.DeleteFunc(service.Instances, func(instance Instance) bool {
		return instance.Status != Live
	})
	if len(service.Instances) == 0 {
		return Service{}, fmt.Errorf("%w: %s has no live instances", ErrServiceNotRegistered, serviceName)
	}
	return service, nil
}
