package main

import (
	"context"
	"drone-inference/src/internal/svc"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"uuid"
)

// unit tests aim to make sure the logic works as intended

// helpers

// registers an instance under a new ID, the way a starting service does
func mustRegister(t *testing.T, r *Registry, serviceName, address string) svc.Instance {
	t.Helper()
	instance, err := r.register(serviceName, uuid.New(), address)
	if err != nil {
		t.Fatalf("register(%q, new ID, %q) failed: %v", serviceName, address, err)
	}
	return instance
}

// finds an instance through lookup so tests don't depend on the internal maps
func lookupInstance(r *Registry, serviceName string, instanceId uuid.UUID) (svc.Instance, bool) {
	service, ok := r.lookup(serviceName)
	if !ok {
		return svc.Instance{}, false
	}
	i := slices.IndexFunc(service.Instances, func(in svc.Instance) bool { return in.ID == instanceId })
	if i == -1 {
		return svc.Instance{}, false
	}
	return service.Instances[i], true
}

// register

func TestRegister(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		testserviceName := "video-receiver"
		testAddress := "123.123.123.123:8080"
		testInstanceId := uuid.New()

		r := newRegistry()

		gotInstance, err := r.register(testserviceName, testInstanceId, testAddress)
		if err != nil {
			t.Fatalf("failed to register service: %v", err)
		}

		// the instance keeps the ID it chose
		want := svc.Instance{ID: testInstanceId, Address: testAddress, Status: svc.Live}
		if gotInstance != want {
			t.Errorf("instance not created correctly, want %+v, got %+v", want, gotInstance)
		}

		service, ok := r.services[testserviceName]
		if !ok {
			t.Fatalf("service was not created, expected %v\nregistry: %v\n", testserviceName, r.services)
		}
		if service.name != testserviceName {
			t.Errorf("service name = %q, want %q", service.name, testserviceName)
		}

		record, ok := service.instances[gotInstance.ID]
		if !ok {
			t.Fatalf("instance %v not stored under its ID, instances: %v", gotInstance.ID, service.instances)
		}
		if record.info != gotInstance {
			t.Errorf("stored instance = %+v, returned %+v", record.info, gotInstance)
		}
		// time is frozen inside the synctest bubble, so both timestamps must equal now exactly
		now := time.Now()
		if !record.lastSeen.Equal(now) || !record.startTime.Equal(now) {
			t.Errorf("lastSeen = %v, startTime = %v, want both %v", record.lastSeen, record.startTime, now)
		}
	})
}

func TestRegisterAddsInstanceToExistingService(t *testing.T) {
	r := newRegistry()

	first := mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")
	second := mustRegister(t, &r, "video-receiver", "10.0.0.2:8080")

	if first.ID == second.ID {
		t.Fatalf("both instances got the same ID %v", first.ID)
	}
	if n := len(r.services); n != 1 {
		t.Errorf("registry has %d services, want 1", n)
	}
	service, _ := r.lookup("video-receiver")
	if n := len(service.Instances); n != 2 {
		t.Fatalf("service has %d instances, want 2", n)
	}
	for _, want := range []svc.Instance{first, second} {
		if got, ok := lookupInstance(&r, "video-receiver", want.ID); !ok || got != want {
			t.Errorf("instance %v: got %+v (found=%v), want %+v", want.ID, got, ok, want)
		}
	}
}

func TestRegisterSameAddressReplacesInstance(t *testing.T) {
	r := newRegistry()
	other := mustRegister(t, &r, "video-receiver", "10.0.0.2:8080")

	// a restarted container: same address, new ID
	first := mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")
	second := mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")

	if _, ok := lookupInstance(&r, "video-receiver", first.ID); ok {
		t.Error("old instance at the same address is still registered")
	}
	for _, want := range []svc.Instance{second, other} {
		if got, ok := lookupInstance(&r, "video-receiver", want.ID); !ok || got != want {
			t.Errorf("instance %v: got %+v (found=%v), want %+v", want.ID, got, ok, want)
		}
	}
}

func TestRegisterKeepsServicesSeparate(t *testing.T) {
	r := newRegistry()

	receiver := mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")
	inference := mustRegister(t, &r, "inference", "10.0.0.2:9000")

	if _, ok := lookupInstance(&r, "video-receiver", inference.ID); ok {
		t.Error("inference instance leaked into video-receiver")
	}
	if _, ok := lookupInstance(&r, "inference", receiver.ID); ok {
		t.Error("video-receiver instance leaked into inference")
	}
}

// IDs only have to be unique within a service: the same ID in another service is another instance
func TestRegisterIdIsPerService(t *testing.T) {
	r := newRegistry()
	sharedId := uuid.New()

	receiver, err := r.register("video-receiver", sharedId, "10.0.0.1:8080")
	if err != nil {
		t.Fatalf("video-receiver: register failed: %v", err)
	}
	inference, err := r.register("inference", sharedId, "10.0.0.2:9000")
	if err != nil {
		t.Fatalf("inference: register failed: %v", err)
	}

	if got, ok := lookupInstance(&r, "video-receiver", sharedId); !ok || got != receiver {
		t.Errorf("video-receiver instance = %+v (found=%v), want %+v", got, ok, receiver)
	}
	if got, ok := lookupInstance(&r, "inference", sharedId); !ok || got != inference {
		t.Errorf("inference instance = %+v (found=%v), want %+v", got, ok, inference)
	}
}

func TestRegisterRejectsNilId(t *testing.T) {
	r := newRegistry()

	_, err := r.register("video-receiver", uuid.Nil(), "10.0.0.1:8080")

	if !errors.Is(err, ErrInvalidInstanceId) {
		t.Errorf("error = %v, want %v", err, ErrInvalidInstanceId)
	}
	if got := r.list(); len(got) != 0 {
		t.Errorf("registry = %v after rejecting the nil ID, want it empty", got)
	}
}

func TestRegisterAddressValidation(t *testing.T) {
	tests := []struct {
		name    string
		address string
		wantErr bool
	}{
		{"ipv4", "10.0.0.1:8080", false},
		{"hostname", "localhost:8080", true},
		{"port out of range", "10.0.0.1:70000", true},
		{"ipv6", "[::1]:8080", false},
		{"empty", "", true},
		{"missing port", "10.0.0.1", true},
		{"unbracketed ipv6", "::1:8080", true},
		{"two ports", "10.0.0.1:8080:9090", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRegistry()

			_, err := r.register("video-receiver", uuid.New(), tt.address)

			if (err != nil) != tt.wantErr {
				t.Fatalf("register(%q) error = %v, wantErr %v", tt.address, err, tt.wantErr)
			}
			// a rejected address must not leave a service behind
			if _, ok := r.lookup("video-receiver"); ok == tt.wantErr {
				t.Errorf("service registered = %v after error = %v", ok, err)
			}
		})
	}
}

// names become map keys, URL path segments, compose hostnames and Kafka topics (logs.<service>),
// so only DNS labels are accepted: lowercase letters, digits and '-', at most 63 characters
func TestRegisterServiceNameValidation(t *testing.T) {
	tests := []struct {
		name        string
		serviceName string
		wantErr     bool
	}{
		{"lowercase", "receiver", false},
		{"hyphenated", "video-feed", false},
		{"digits", "ml2", false},
		{"single character", "a", false},
		{"63 characters", strings.Repeat("a", 63), false},
		{"empty", "", true},
		{"64 characters", strings.Repeat("a", 64), true},
		{"uppercase", "Receiver", true},
		{"leading hyphen", "-feed", true},
		{"trailing hyphen", "feed-", true},
		{"underscore", "video_feed", true},
		{"dot", "video.feed", true},
		{"slash", "a/b", true},
		{"path traversal", "../../x", true},
		{"space", " ", true},
		{"trailing newline", "receiver\n", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRegistry()

			_, err := r.register(tt.serviceName, uuid.New(), "10.0.0.1:8080")

			if tt.wantErr {
				if !errors.Is(err, ErrInvalidServiceName) {
					t.Fatalf("register(%q) error = %v, want %v", tt.serviceName, err, ErrInvalidServiceName)
				}
				// rejected, not fixed up: no service under this name or a cleaned version of it
				if got := r.list(); len(got) != 0 {
					t.Errorf("registry = %v after rejecting %q, want it empty", got, tt.serviceName)
				}
				return
			}
			if err != nil {
				t.Fatalf("register(%q) failed: %v", tt.serviceName, err)
			}
			if _, ok := r.lookup(tt.serviceName); !ok {
				t.Errorf("service %q not registered", tt.serviceName)
			}
		})
	}
}

// lookup

func TestLookupUnknownService(t *testing.T) {
	r := newRegistry()
	mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")

	got, ok := r.lookup("inference")

	if ok {
		t.Errorf("lookup of unregistered service returned ok, service: %+v", got)
	}
	if got.Name != "" || got.Description != "" || got.Instances != nil {
		t.Errorf("want zero-value Service, got %+v", got)
	}
}

func TestLookup(t *testing.T) {
	testserviceName := "video-receiver"

	r := newRegistry()
	first := mustRegister(t, &r, testserviceName, "123.123.123.123:8080")
	second := mustRegister(t, &r, testserviceName, "123.123.123.124:8080")

	gotService, ok := r.lookup(testserviceName)
	if !ok {
		t.Fatalf("service %q not found after registering it", testserviceName)
	}

	if gotService.Name != testserviceName {
		t.Errorf("name = %q, want %q", gotService.Name, testserviceName)
	}
	if len(gotService.Instances) != 2 {
		t.Fatalf("service has %d instances, want 2: %+v", len(gotService.Instances), gotService.Instances)
	}
	// instances come from a map so their order is random: search, don't index
	for _, want := range []svc.Instance{first, second} {
		if !slices.Contains(gotService.Instances, want) {
			t.Errorf("instance %+v missing from lookup result %+v", want, gotService.Instances)
		}
	}
}

func TestLookupReturnsSnapshot(t *testing.T) {
	r := newRegistry()
	instance := mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")

	// Service is returned by value, so only the Instances slice could share memory with the registry
	got, _ := r.lookup("video-receiver")
	got.Instances[0].Status = svc.Down

	if stored, _ := lookupInstance(&r, "video-receiver", instance.ID); stored.Status != svc.Live {
		t.Errorf("changing a returned instance changed the registry: status %q", stored.Status)
	}
}

// list

func TestListEmptyRegistry(t *testing.T) {
	r := newRegistry()

	got := r.list()

	// a nil map encodes to JSON null, an empty one to {}
	if got == nil {
		t.Error("list returned a nil map, want an empty one")
	}
	if len(got) != 0 {
		t.Errorf("list returned %d services, want 0", len(got))
	}
}

func TestListReturnsAllServices(t *testing.T) {
	r := newRegistry()
	mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")
	mustRegister(t, &r, "video-receiver", "10.0.0.2:8080")
	mustRegister(t, &r, "inference", "10.0.0.3:9000")

	got := r.list()

	want := map[string]int{"video-receiver": 2, "inference": 1}
	if len(got) != len(want) {
		t.Fatalf("list returned %d services, want %d: %+v", len(got), len(want), got)
	}
	for name, instances := range want {
		service, ok := got[name]
		if !ok {
			t.Errorf("service %q missing from list", name)
			continue
		}
		if service.Name != name {
			t.Errorf("list[%q].Name = %q", name, service.Name)
		}
		if len(service.Instances) != instances {
			t.Errorf("list[%q] has %d instances, want %d", name, len(service.Instances), instances)
		}
	}
}

func TestListReturnsSnapshot(t *testing.T) {
	r := newRegistry()
	mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")

	got := r.list()
	delete(got, "video-receiver")
	got["inference"] = svc.Service{Name: "inference"}

	if _, ok := r.lookup("video-receiver"); !ok {
		t.Error("deleting from the returned map removed the service from the registry")
	}
	if _, ok := r.lookup("inference"); ok {
		t.Error("adding to the returned map added a service to the registry")
	}
}

// snapshot

func TestSnapshotWithoutInstances(t *testing.T) {
	record := serviceRecord{
		name:        "video-receiver",
		description: "receives drone video",
		instances:   map[uuid.UUID]instanceRecord{},
	}

	got := record.snapshot()

	if got.Name != record.name || got.Description != record.description {
		t.Errorf("snapshot = %+v, want name %q and description %q", got, record.name, record.description)
	}
	// a nil slice encodes to JSON null, an empty one to []
	if got.Instances == nil || len(got.Instances) != 0 {
		t.Errorf("instances = %#v, want an empty non-nil slice", got.Instances)
	}
}

// deregister

func TestDeregisterErrors(t *testing.T) {
	r := newRegistry()
	mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")

	tests := []struct {
		name        string
		serviceName string
		instanceId  uuid.UUID
		wantErr     error
	}{
		{"unknown service", "inference", uuid.New(), ErrServiceNotFound},
		{"unknown instance", "video-receiver", uuid.New(), ErrInstanceNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := r.deregister(tt.serviceName, tt.instanceId)

			if !errors.Is(err, tt.wantErr) {
				t.Errorf("error = %v, want %v", err, tt.wantErr)
			}
			if got != (svc.Instance{}) {
				t.Errorf("returned instance = %+v, want zero value", got)
			}
		})
	}
}

func TestDeregisterMarksInstanceDown(t *testing.T) {
	r := newRegistry()
	leaving := mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")
	staying := mustRegister(t, &r, "video-receiver", "10.0.0.2:8080")

	got, err := r.deregister("video-receiver", leaving.ID)
	if err != nil {
		t.Fatalf("deregister failed: %v", err)
	}

	want := leaving
	want.Status = svc.Down
	if got != want {
		t.Errorf("deregister returned %+v, want %+v", got, want)
	}
	// the instance stays visible as Down until cleanup removes it
	if stored, ok := lookupInstance(&r, "video-receiver", leaving.ID); !ok || stored.Status != svc.Down {
		t.Errorf("stored instance = %+v (found=%v), want status %q", stored, ok, svc.Down)
	}
	if stored, _ := lookupInstance(&r, "video-receiver", staying.ID); stored.Status != svc.Live {
		t.Errorf("other instance status = %q, want %q", stored.Status, svc.Live)
	}
}

// register: a known ID

// a register retried after its response was lost finds the instance already registered
func TestRegisterRejectsAlreadyRegistered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRegistry()
		instance := mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")
		lastSeen := r.services["video-receiver"].instances[instance.ID].lastSeen

		time.Sleep(HEARTBEAT_INTERVAL)
		_, err := r.register("video-receiver", instance.ID, instance.Address)

		if !errors.Is(err, ErrInstanceAlreadyRegistered) {
			t.Fatalf("error = %v, want %v", err, ErrInstanceAlreadyRegistered)
		}
		// nothing changes: registering isn't a heartbeat, only renew extends the lease
		record := r.services["video-receiver"].instances[instance.ID]
		if record.info != instance {
			t.Errorf("instance changed from %+v to %+v", instance, record.info)
		}
		if !record.lastSeen.Equal(lastSeen) {
			t.Errorf("lastSeen moved from %v to %v, want register not to renew the lease", lastSeen, record.lastSeen)
		}
	})
}

func TestRegisterRejectsDownInstance(t *testing.T) {
	r := newRegistry()
	instance := mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")
	if _, err := r.deregister("video-receiver", instance.ID); err != nil {
		t.Fatalf("deregister failed: %v", err)
	}

	_, err := r.register("video-receiver", instance.ID, instance.Address)

	if !errors.Is(err, ErrInstanceDown) {
		t.Errorf("error = %v, want %v", err, ErrInstanceDown)
	}
	if record := r.services["video-receiver"].instances[instance.ID]; record.info.Status != svc.Down {
		t.Errorf("status = %q after a rejected register, want %q", record.info.Status, svc.Down)
	}
}

// another process claiming a registered ID is rejected, and the first one keeps it
func TestRegisterRejectsIdAtAnotherAddress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRegistry()
		owner := mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")
		lastSeen := r.services["video-receiver"].instances[owner.ID].lastSeen

		time.Sleep(HEARTBEAT_INTERVAL)
		_, err := r.register("video-receiver", owner.ID, "10.0.0.2:8080")

		if !errors.Is(err, ErrInstanceIdTaken) {
			t.Fatalf("error = %v, want %v", err, ErrInstanceIdTaken)
		}
		record := r.services["video-receiver"].instances[owner.ID]
		if record.info != owner {
			t.Errorf("owner changed from %+v to %+v", owner, record.info)
		}
		if !record.lastSeen.Equal(lastSeen) {
			t.Errorf("lastSeen moved from %v to %v, want the rejected claim not to renew the owner", lastSeen, record.lastSeen)
		}
		if n := len(r.services["video-receiver"].instances); n != 1 {
			t.Errorf("service has %d instances, want only the owner", n)
		}
	})
}

// renew

func TestRenewUpdatesLastSeen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRegistry()
		instance := mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")
		startTime := r.services["video-receiver"].instances[instance.ID].startTime

		time.Sleep(HEARTBEAT_INTERVAL)
		renewed, err := r.renew("video-receiver", instance.ID)
		if err != nil {
			t.Fatalf("renew failed: %v", err)
		}
		if renewed != instance {
			t.Errorf("renew returned %+v, want %+v", renewed, instance)
		}

		record := r.services["video-receiver"].instances[instance.ID]
		if now := time.Now(); !record.lastSeen.Equal(now) {
			t.Errorf("lastSeen = %v, want %v", record.lastSeen, now)
		}
		if !record.startTime.Equal(startTime) {
			t.Errorf("startTime changed from %v to %v", startTime, record.startTime)
		}
		if record.info != instance {
			t.Errorf("instance info changed from %+v to %+v", instance, record.info)
		}
	})
}

func TestRenewRejectsDownInstance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRegistry()
		instance := mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")
		if _, err := r.deregister("video-receiver", instance.ID); err != nil {
			t.Fatalf("deregister failed: %v", err)
		}
		lastSeen := r.services["video-receiver"].instances[instance.ID].lastSeen

		// a heartbeat that lands after deregister but before cleanup removes the instance
		time.Sleep(HEARTBEAT_INTERVAL)
		_, err := r.renew("video-receiver", instance.ID)

		if !errors.Is(err, ErrInstanceDown) {
			t.Errorf("error = %v, want %v", err, ErrInstanceDown)
		}
		// a rejected heartbeat must not revive the instance or extend its lease
		record := r.services["video-receiver"].instances[instance.ID]
		if record.info.Status != svc.Down {
			t.Errorf("status = %q after a rejected heartbeat, want %q", record.info.Status, svc.Down)
		}
		if !record.lastSeen.Equal(lastSeen) {
			t.Errorf("lastSeen moved from %v to %v, want it unchanged", lastSeen, record.lastSeen)
		}
	})
}

// an instance the registry has forgotten gets a not-found error, so it knows to register again
func TestRenewUnknownInstance(t *testing.T) {
	r := newRegistry()
	receiver := mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")

	tests := []struct {
		name        string
		serviceName string
		instanceId  uuid.UUID
		want        error
	}{
		{"unregistered service", "inference-receiver", receiver.ID, ErrServiceNotFound},
		{"unknown instance", "video-receiver", uuid.New(), ErrInstanceNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := r.renew(tt.serviceName, tt.instanceId)
			if !errors.Is(err, tt.want) {
				t.Errorf("error = %v, want %v", err, tt.want)
			}
		})
	}
	// a failed renew doesn't create anything
	if _, ok := r.lookup("inference-receiver"); ok {
		t.Error("renew of an unregistered service created it")
	}
}

// cleanup

func TestCleanupTTLBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRegistry()
		instance := mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")

		time.Sleep(TTL)
		r.cleanup()
		if _, ok := lookupInstance(&r, "video-receiver", instance.ID); !ok {
			t.Fatal("instance removed at exactly TTL, want it kept until TTL is exceeded")
		}

		time.Sleep(time.Nanosecond)
		r.cleanup()
		if _, ok := r.lookup("video-receiver"); ok {
			t.Error("service still registered after its only instance exceeded TTL")
		}
	})
}

func TestCleanupRemovesOnlyExpiredInstances(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRegistry()
		old := mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")
		time.Sleep(TTL / 2)
		fresh := mustRegister(t, &r, "video-receiver", "10.0.0.2:8080")
		time.Sleep(TTL/2 + time.Nanosecond)

		r.cleanup()

		if _, ok := lookupInstance(&r, "video-receiver", old.ID); ok {
			t.Error("expired instance was not removed")
		}
		if _, ok := lookupInstance(&r, "video-receiver", fresh.ID); !ok {
			t.Error("instance within TTL was removed")
		}
	})
}

func TestCleanupKeepsInstanceWithRenewedLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRegistry()
		instance := mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")

		// heartbeat for several TTLs; the instance must never be removed
		for elapsed := time.Duration(0); elapsed < 3*TTL; elapsed += HEARTBEAT_INTERVAL {
			time.Sleep(HEARTBEAT_INTERVAL)
			r.cleanup()
			if _, err := r.renew("video-receiver", instance.ID); err != nil {
				t.Fatalf("renew after %v failed: %v", elapsed+HEARTBEAT_INTERVAL, err)
			}
		}
	})
}

func TestCleanupRemovesDownInstance(t *testing.T) {
	r := newRegistry()
	down := mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")
	live := mustRegister(t, &r, "video-receiver", "10.0.0.2:8080")
	if _, err := r.deregister("video-receiver", down.ID); err != nil {
		t.Fatalf("deregister failed: %v", err)
	}

	r.cleanup()

	if _, ok := lookupInstance(&r, "video-receiver", down.ID); ok {
		t.Error("down instance was not removed")
	}
	if _, ok := lookupInstance(&r, "video-receiver", live.ID); !ok {
		t.Error("live instance was removed")
	}
}

func TestCleanupRemovesServiceWithNoInstances(t *testing.T) {
	r := newRegistry()
	instance := mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")
	mustRegister(t, &r, "inference", "10.0.0.2:9000")
	if _, err := r.deregister("video-receiver", instance.ID); err != nil {
		t.Fatalf("deregister failed: %v", err)
	}

	r.cleanup()

	if _, ok := r.lookup("video-receiver"); ok {
		t.Error("service with no instances left was not removed")
	}
	if _, ok := r.lookup("inference"); !ok {
		t.Error("unrelated service was removed")
	}
}

// monitor

func TestMonitorCleansUpEveryTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRegistry()
		instance := mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")
		if _, err := r.deregister("video-receiver", instance.ID); err != nil {
			t.Fatalf("deregister failed: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go r.monitor(ctx)

		// half-tick offsets stop the test waking at the same instant as the ticker
		time.Sleep(REGISTRY_UPDATE_LOOP / 2)
		if _, ok := r.lookup("video-receiver"); !ok {
			t.Fatal("instance removed before the first tick")
		}

		time.Sleep(REGISTRY_UPDATE_LOOP)
		if _, ok := r.lookup("video-receiver"); ok {
			t.Error("down instance still registered after the first tick")
		}
	})
}

func TestMonitorExpiresInstanceThatStopsHeartbeating(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRegistry()
		instance := mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go r.monitor(ctx)

		time.Sleep(REGISTRY_UPDATE_LOOP / 2)
		for range 5 {
			time.Sleep(HEARTBEAT_INTERVAL)
			if _, err := r.renew("video-receiver", instance.ID); err != nil {
				t.Fatalf("heartbeat while the instance should be alive failed: %v", err)
			}
		}

		// stop heartbeating; give the monitor TTL plus a couple of ticks to notice
		time.Sleep(TTL + 2*REGISTRY_UPDATE_LOOP)
		if _, ok := r.lookup("video-receiver"); ok {
			t.Error("instance still registered after missing heartbeats for longer than TTL")
		}
		// the registry forgot it: its next heartbeat is not found, so it registers again under the same ID
		if _, err := r.renew("video-receiver", instance.ID); !errors.Is(err, ErrServiceNotFound) {
			t.Errorf("heartbeat after expiry: error = %v, want %v", err, ErrServiceNotFound)
		}
		got, err := r.register("video-receiver", instance.ID, instance.Address)
		if err != nil || got != instance {
			t.Errorf("register after expiry: got %+v, err = %v, want %+v registered again", got, err, instance)
		}
	})
}

func TestMonitorStopsWhenContextCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRegistry()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			r.monitor(ctx)
			close(done)
		}()

		synctest.Wait() // monitor is idle, waiting for a tick
		cancel()
		synctest.Wait()

		select {
		case <-done:
		default:
			t.Error("monitor still running after its context was cancelled")
		}
	})
}

// concurrency: run with -race, every method must hold the lock while it touches the maps

func TestConcurrentAccess(t *testing.T) {
	r := newRegistry()
	anchor := mustRegister(t, &r, "video-receiver", "10.0.0.1:8080")

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			// one address per goroutine, so goroutines don't replace each other's instances
			address := fmt.Sprintf("10.0.1.%d:8080", g)
			for range 50 {
				instance, err := r.register("video-receiver", uuid.New(), address)
				if err != nil {
					t.Errorf("register failed: %v", err)
					return
				}
				if _, err := r.renew("video-receiver", anchor.ID); err != nil {
					t.Errorf("renew failed: %v", err)
				}
				r.lookup("video-receiver")
				r.list()
				if _, err := r.deregister("video-receiver", instance.ID); err != nil {
					t.Errorf("deregister failed: %v", err)
				}
				r.cleanup()
			}
		})
	}
	wg.Wait()

	service, _ := r.lookup("video-receiver")
	if len(service.Instances) != 1 || service.Instances[0].ID != anchor.ID {
		t.Errorf("instances = %+v, want only the anchor %v left", service.Instances, anchor.ID)
	}
}
