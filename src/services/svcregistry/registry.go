package main

import (
	"context"
	"drone-inference/src/internal/svc"
	"errors"
	"log/slog"
	"sync"
	"time"
	"uuid"
)

const (
	REGISTRY_UPDATE_LOOP = 1 * time.Second
	HEARTBEAT_INTERVAL   = 3 * time.Second
	TTL                  = 3*HEARTBEAT_INTERVAL + 1*time.Second
)

var (
	ErrServiceNotFound  = errors.New("service not found")
	ErrInstanceNotFound = errors.New("instance not found")
	ErrInstanceDown     = errors.New("instance is down")
	ErrInstanceIdTaken  = errors.New("instance ID is registered at another address")
	// the instance is registered at this address already: usually a register retried after its
	// response was lost, so unlike ErrInstanceIdTaken it isn't a bug
	ErrInstanceAlreadyRegistered = errors.New("instance is already registered")
	ErrInvalidAddress            = errors.New("bad address input")
	ErrInvalidServiceName        = errors.New("invalid service name")
	ErrInvalidInstanceId         = errors.New("invalid instance ID")
)

type instanceRecord struct {
	info      svc.Instance
	lastSeen  time.Time
	startTime time.Time
}

type serviceRecord struct {
	name        string
	description string
	instances   map[uuid.UUID]instanceRecord
}

// returns a snapshot of that the service looks like at the time
func (sr *serviceRecord) snapshot() svc.Service {
	service := svc.Service{
		Name:        sr.name,
		Description: sr.description,
		Instances:   make([]svc.Instance, 0, len(sr.instances)),
	}
	for _, instance := range sr.instances {
		service.Instances = append(service.Instances, instance.info)
	}
	return service
}

type Registry struct {
	mu       sync.RWMutex
	services map[string]*serviceRecord
}

func newRegistry() Registry {
	return Registry{services: make(map[string]*serviceRecord)}
}

// register adds an instance to a service under the ID it chose. IDs are unique within a service,
// not across services. An ID already in the service is an error, and nothing changes:
//   - same address: ErrInstanceAlreadyRegistered. Usually a register retried after its response
//     was lost, so the instance is registered either way.
//   - another address: ErrInstanceIdTaken. Another process has this ID, and the first one keeps it.
//   - marked down: ErrInstanceDown. It can register again once cleanup has removed it.
//
// A new ID replaces any instance of the service at the same address: an address only registers
// under a new ID after a restart, so the old entry is stale.
func (r *Registry) register(serviceName string, instanceId uuid.UUID, address string) (svc.Instance, error) {
	if !svc.ValidAddress(address) {
		return svc.Instance{}, ErrInvalidAddress
	}
	if !svc.ValidServiceName(serviceName) {
		return svc.Instance{}, ErrInvalidServiceName
	}
	// the zero UUID means the client never set its ID
	if instanceId == uuid.Nil() {
		return svc.Instance{}, ErrInvalidInstanceId
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	service, ok := r.services[serviceName]
	if !ok {
		service = &serviceRecord{
			name:      serviceName,
			instances: make(map[uuid.UUID]instanceRecord),
		}
		r.services[serviceName] = service
	}

	// known ID: deregistered, claimed by another process, or already registered by this one
	if existing, ok := service.instances[instanceId]; ok {
		if existing.info.Status == svc.Down {
			return svc.Instance{}, ErrInstanceDown
		}
		if existing.info.Address != address {
			slog.Warn("instance ID claimed from another address - rejected", "serviceName", serviceName,
				"instance", existing.info, "claimed.address", address)
			return svc.Instance{}, ErrInstanceIdTaken
		}
		return svc.Instance{}, ErrInstanceAlreadyRegistered
	}

	// new ID: an instance already at this address is the same container before a restart
	for id, stale := range service.instances {
		if stale.info.Address == address {
			delete(service.instances, id)
			slog.Warn("instance with same address exists - deleting old instance", "serviceName", serviceName, "instance", stale.info)
		}
	}

	now := time.Now()
	record := instanceRecord{
		info: svc.Instance{
			ID:      instanceId,
			Address: address,
			Status:  svc.Live,
		},
		lastSeen:  now,
		startTime: now,
	}
	service.instances[instanceId] = record

	slog.Info("instance registered", "serviceName", serviceName, "instance", record.info)
	return record.info, nil
}

// renew moves an instance's lastSeen, so cleanup keeps it for another TTL. Instances call it as
// their heartbeat.
//   - marked down: ErrInstanceDown, so a heartbeat racing the instance's own deregister can't bring
//     it back.
//   - ErrServiceNotFound or ErrInstanceNotFound: the registry has forgotten the instance (it
//     restarted, or cleanup removed it), so the instance has to register again.
func (r *Registry) renew(serviceName string, instanceId uuid.UUID) (svc.Instance, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	service, ok := r.services[serviceName]
	if !ok {
		return svc.Instance{}, ErrServiceNotFound
	}
	instance, ok := service.instances[instanceId]
	if !ok {
		return svc.Instance{}, ErrInstanceNotFound
	}
	if instance.info.Status == svc.Down {
		return instance.info, ErrInstanceDown
	}

	instance.lastSeen = time.Now()
	service.instances[instanceId] = instance
	return instance.info, nil
}

// Function looks to see if the service name is in the registry
// if it is available it will return a copy of the struct and a bool flag to indicate found
// otherwise returns a nil value Service struct and a false
func (r *Registry) lookup(serviceName string) (svc.Service, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	service, ok := r.services[serviceName]
	if !ok {
		return svc.Service{}, false
	}
	return service.snapshot(), true
}

// Function returns a list of all registered services
func (r *Registry) list() map[string]svc.Service {
	registry := make(map[string]svc.Service)

	r.mu.RLock()
	defer r.mu.RUnlock()

	for serviceName, service := range r.services {
		registry[serviceName] = service.snapshot()
	}

	return registry
}

// expires an instance by changing the status using the service id and instance id
// this allows services to shutdown gracefully
func (r *Registry) deregister(serviceName string, instanceId uuid.UUID) (svc.Instance, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if service, ok := r.services[serviceName]; ok {
		instance, ok := service.instances[instanceId]
		if ok {
			instance.info.Status = svc.Down
			service.instances[instanceId] = instance
			slog.Info("deregistered instance", "serviceName", serviceName, "instance", instance.info)
			return instance.info, nil
		}
		return svc.Instance{}, ErrInstanceNotFound
	}
	return svc.Instance{}, ErrServiceNotFound
}

func (r *Registry) cleanup() {
	r.mu.Lock()
	defer r.mu.Unlock()

	for serviceName, service := range r.services {
		for instanceId, instance := range service.instances {
			if time.Since(instance.lastSeen) > TTL {
				// service is offline
				delete(service.instances, instanceId)
				slog.Info("instance removed - TTL exceeded", "serviceName", serviceName, "instance", instance.info)
			} else if instance.info.Status == svc.Down {
				// service has shutdown
				delete(service.instances, instanceId)
				slog.Info("instance removed - Status == Down", "serviceName", serviceName, "instance", instance.info)
			}
		}

		// if all instances of the service are offline, remove service
		if len(service.instances) == 0 {
			delete(r.services, serviceName)
			slog.Debug("service removed - no instances", "serviceName", serviceName)
		}
	}
}

// the main loop that looks through instances and cleans up any dead instances
func (r *Registry) monitor(ctx context.Context) {
	ticker := time.NewTicker(REGISTRY_UPDATE_LOOP)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			slog.Info("stopping monitor", "reason", context.Cause(ctx))
			return
		case <-ticker.C:
			r.cleanup()
		}
	}

}
