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
	ErrServiceNotFound    = errors.New("service not found")
	ErrInstanceNotFound   = errors.New("instance not found")
	ErrInstanceDown       = errors.New("instance is down")
	ErrInvalidAddress     = errors.New("bad address input")
	ErrInvalidServiceName = errors.New("invalid service name")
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

// Function registers an instance of a service into the registry.
// A service can only exist when there's at least one instance of it
// if new service, add to registry, if new instance add to service list
// if address is already registered, assign new ID and re-register and remove the old instance
func (r *Registry) register(serviceName string, address string) (svc.Instance, error) {
	// TODO accept description what if name matches but description doesn't?

	if !svc.ValidAddress(address) {
		return svc.Instance{}, ErrInvalidAddress
	}

	if !svc.ValidServiceName(serviceName) {
		return svc.Instance{}, ErrInvalidServiceName
	}

	instanceId := uuid.New()
	instance := instanceRecord{
		info: svc.Instance{
			ID:      instanceId,
			Address: address,
			Status:  svc.Live,
		},
		lastSeen:  time.Now(),
		startTime: time.Now(),
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	service, ok := r.services[serviceName]
	if !ok {
		r.services[serviceName] = &serviceRecord{
			name:      serviceName,
			instances: map[uuid.UUID]instanceRecord{instanceId: instance},
		}
	} else {
		// if the same address is already registered, we need to de-register it
		for id, existing := range service.instances {
			if existing.info.Address == address {
				delete(service.instances, id)
				slog.Warn("instance with same address exists - deleting old instance", "serviceName", serviceName, "instance", existing.info)
			}
		}
		service.instances[instanceId] = instance
	}

	slog.Info("instance registered", "serviceName", serviceName, "instance", instance.info)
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

// updates the last signal from a service instance
// if a service has de-registered (Status == svc.Down) it must re-register. A heartbeat will be rejected
func (r *Registry) renewLease(serviceName string, instanceId uuid.UUID) (svc.Instance, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if service, ok := r.services[serviceName]; ok {
		if instance, ok := service.instances[instanceId]; ok {
			if instance.info.Status == svc.Down {
				return instance.info, ErrInstanceDown
			}
			instance.lastSeen = time.Now()
			service.instances[instanceId] = instance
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
		// TODO optimise leetcode style, we are doing O(services*instances) with this loop
		select {
		case <-ctx.Done():
			slog.Info("stopping monitor", "reason", context.Cause(ctx))
			return
		case <-ticker.C:
			r.cleanup()
		}
	}

}
