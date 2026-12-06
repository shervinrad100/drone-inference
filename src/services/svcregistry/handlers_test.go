package main

import (
	"bytes"
	"drone-inference/src/internal/svc"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"uuid"
)

// the purpose is to just test the response shape

// builds the PUT an instance sends to register
func putInstanceRequest(serviceName, instanceId string, body io.Reader) *http.Request {
	req := httptest.NewRequest(
		http.MethodPut,
		fmt.Sprintf("/services/%s/instances/%s", serviceName, instanceId),
		body,
	)
	req.Header.Set("Content-Type", "application/json")
	return req
}

func registrationBody(address string) io.Reader {
	jsonBytes, _ := json.Marshal(svc.RegisterInstanceRequest{Address: address})
	return bytes.NewReader(jsonBytes)
}

// builds the PUT an instance sends as its heartbeat
func renewLeaseRequest(serviceName, instanceId string) *http.Request {
	return httptest.NewRequest(
		http.MethodPut,
		fmt.Sprintf("/services/%s/instances/%s/lease", serviceName, instanceId),
		nil,
	)
}

func TestRegisterInstance(t *testing.T) {
	s := &server{registry: newRegistry()}

	// build the request and response writer
	testServiceName := "video-receiver"
	testAddress := "0.0.0.1:8080"
	testInstanceId := uuid.New()
	req := putInstanceRequest(testServiceName, testInstanceId.String(), registrationBody(testAddress))
	w := httptest.NewRecorder()

	// make the call
	s.routes().ServeHTTP(w, req)

	// check status code
	expectedCode := http.StatusCreated
	if w.Code != expectedCode {
		t.Errorf("bad response code, expected: %v but got %v\nbody: %s\n",
			expectedCode, w.Code, w.Body.String())
	}

	wantLocation := fmt.Sprintf("/services/%s/instances/%s", testServiceName, testInstanceId)
	if got := w.Header().Get("Location"); got != wantLocation {
		t.Errorf("bad location, expected: %s but got %q", wantLocation, got)
	}

	// check the response shape: the instance under the ID it chose
	var resp svc.RegisterInstanceResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to unmarshal response into a RegisterInstanceResponse: %v", err)
	}

	want := svc.Instance{ID: testInstanceId, Address: testAddress, Status: svc.Live}
	if resp.Instance != want {
		t.Errorf("failed to create the instance, expected: %v but got %v", want, resp.Instance)
	}
	if want := int64(TTL / time.Second); resp.LeaseDurationSeconds != want {
		t.Errorf("bad lease duration, expected: %d but got %d", want, resp.LeaseDurationSeconds)
	}

}

func TestRegisterInstanceWithBadRequest(t *testing.T) {
	validId := uuid.New().String()
	// raw JSON, so each body reaches the check its name says
	tests := []struct {
		name       string
		instanceId string
		body       string
	}{
		{"bad field name", validId, `{"foo": "0.0.0.1:8080"}`},
		{"bad json value", validId, `{"address": 123}`},
		{"missing fields", validId, `{}`},
		{"hostname address", validId, `{"address": "localhost:8080"}`},
		{"not a uuid", "not-a-uuid", `{"address": "0.0.0.1:8080"}`},
		{"truncated uuid", "f81d4fae-7dec", `{"address": "0.0.0.1:8080"}`},
		{"nil uuid", uuid.Nil().String(), `{"address": "0.0.0.1:8080"}`},
	}

	// set up server
	s := &server{registry: newRegistry()}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := putInstanceRequest("video-receiver", tt.instanceId, strings.NewReader(tt.body))
			w := httptest.NewRecorder()

			s.routes().ServeHTTP(w, req)

			// check status code
			expectedCode := http.StatusBadRequest
			if w.Code != expectedCode {
				t.Errorf("bad response code, expected: %v but got %v\nbody: %s\n",
					expectedCode, w.Code, w.Body.String())
			}
		})
	}

	// nothing invalid was registered
	if got := s.registry.list(); len(got) != 0 {
		t.Errorf("registry = %v after only bad requests, want it empty", got)
	}
}

func TestRenewLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &server{registry: newRegistry()}
		testServiceName := "video-receiver"
		instance := mustRegister(t, &s.registry, testServiceName, "0.0.0.1:8080")

		// one heartbeat interval later, the instance renews its lease
		time.Sleep(HEARTBEAT_INTERVAL)
		req := renewLeaseRequest(testServiceName, instance.ID.String())
		w := httptest.NewRecorder()

		// make the call
		s.routes().ServeHTTP(w, req)

		// check status code
		expectedCode := http.StatusOK
		if w.Code != expectedCode {
			t.Fatalf("bad response code, expected: %v but got %v\nbody: %s\n",
				expectedCode, w.Code, w.Body.String())
		}

		if got := w.Header().Get("Content-Type"); got != "application/json" {
			t.Errorf("bad content type, expected: application/json but got %q", got)
		}

		// check the response shape: the same instance, still live, with a fresh lease
		var resp svc.RegisterInstanceResponse
		if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
			t.Fatalf("failed to unmarshal response into a RegisterInstanceResponse: %v", err)
		}
		if resp.Instance != instance {
			t.Errorf("bad instance, expected: %v but got %v", instance, resp.Instance)
		}
		if want := int64(TTL / time.Second); resp.LeaseDurationSeconds != want {
			t.Errorf("bad lease duration, expected: %d but got %d", want, resp.LeaseDurationSeconds)
		}

		// check the lease was renewed, not just answered
		record := s.registry.services[testServiceName].instances[instance.ID]
		if now := time.Now(); !record.lastSeen.Equal(now) {
			t.Errorf("lastSeen = %v, want %v", record.lastSeen, now)
		}
	})
}

func TestRenewLeaseErrors(t *testing.T) {
	tests := []struct {
		name         string
		serviceName  string
		instanceId   func(registered svc.Instance) string
		deregister   bool
		expectedCode int
	}{
		// the registry forgot the instance, so it has to register again
		{"unregistered service", "inference-receiver", func(i svc.Instance) string { return i.ID.String() }, false, http.StatusNotFound},
		{"unknown instance", "video-receiver", func(svc.Instance) string { return uuid.New().String() }, false, http.StatusNotFound},
		// a heartbeat racing the instance's own deregister
		{"down instance", "video-receiver", func(i svc.Instance) string { return i.ID.String() }, true, http.StatusConflict},
		{"not a uuid", "video-receiver", func(svc.Instance) string { return "not-a-uuid" }, false, http.StatusBadRequest},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &server{registry: newRegistry()}
			instance := mustRegister(t, &s.registry, "video-receiver", "0.0.0.1:8080")
			if tt.deregister {
				if _, err := s.registry.deregister("video-receiver", instance.ID); err != nil {
					t.Fatalf("failed to deregister video-receiver: %v", err)
				}
			}

			req := renewLeaseRequest(tt.serviceName, tt.instanceId(instance))
			w := httptest.NewRecorder()

			s.routes().ServeHTTP(w, req)

			if w.Code != tt.expectedCode {
				t.Errorf("bad response code, expected: %v but got %v\nbody: %s\n",
					tt.expectedCode, w.Code, w.Body.String())
			}
		})
	}
}

func TestRegisterInstanceConflict(t *testing.T) {
	tests := []struct {
		name       string
		address    string
		down       bool
		wantReason string
	}{
		// a register retried after its response was lost
		{"already registered", "0.0.0.1:8080", false, svc.ReasonInstanceAlreadyRegistered},
		// registering again before cleanup has removed the deregistered instance
		{"down instance", "0.0.0.1:8080", true, svc.ReasonInstanceDown},
		// another process claiming a registered ID
		{"id taken at another address", "0.0.0.2:8080", false, svc.ReasonInstanceIdTaken},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &server{registry: newRegistry()}
			instance := mustRegister(t, &s.registry, "video-receiver", "0.0.0.1:8080")
			if tt.down {
				if _, err := s.registry.deregister("video-receiver", instance.ID); err != nil {
					t.Fatalf("failed to deregister video-receiver: %v", err)
				}
			}

			req := putInstanceRequest("video-receiver", instance.ID.String(), registrationBody(tt.address))
			w := httptest.NewRecorder()

			s.routes().ServeHTTP(w, req)

			expectedCode := http.StatusConflict
			if w.Code != expectedCode {
				t.Errorf("bad response code, expected: %v but got %v\nbody: %s\n",
					expectedCode, w.Code, w.Body.String())
			}
			// the client tells the 409s apart by this text
			if got := strings.TrimSpace(w.Body.String()); got != tt.wantReason {
				t.Errorf("bad reason, expected: %q but got %q", tt.wantReason, got)
			}
		})
	}
}

func TestGetServiceById(t *testing.T) {
	s := &server{registry: newRegistry()}

	// register two instances of the service we look up, and one of another service
	testServiceName := "video-receiver"
	want := make(map[string]svc.Instance) // keyed by address
	for _, address := range []string{"0.0.0.1:8080", "0.0.0.2:8080"} {
		want[address] = mustRegister(t, &s.registry, testServiceName, address)
	}
	mustRegister(t, &s.registry, "video-store", "0.0.0.3:8081")

	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/services/%s", testServiceName), nil)
	w := httptest.NewRecorder()

	// make the call
	s.routes().ServeHTTP(w, req)

	// check status code
	expectedCode := http.StatusOK
	if w.Code != expectedCode {
		t.Fatalf("bad response code, expected: %v but got %v\nbody: %s\n",
			expectedCode, w.Code, w.Body.String())
	}

	if got := w.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("bad content type, expected: application/json but got %q", got)
	}

	// check the response shape: this service's instances, all of them and nothing else
	var resp svc.Service
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to unmarshal response into a Service: %v", err)
	}

	if resp.Name != testServiceName {
		t.Errorf("bad service name, expected: %s but got %s", testServiceName, resp.Name)
	}
	if len(resp.Instances) != len(want) {
		t.Fatalf("bad number of instances, expected: %d but got %d\ninstances: %v",
			len(want), len(resp.Instances), resp.Instances)
	}
	for _, instance := range resp.Instances {
		if instance != want[instance.Address] {
			t.Errorf("unexpected instance: %v", instance)
		}
	}
}

func TestGetServiceByIdNotFound(t *testing.T) {
	tests := []struct {
		name        string
		serviceName string
	}{
		{"unregistered service", "video-store"},
		{"invalid service name", "Video_Receiver"},
	}

	// set up server with one service, so the lookups don't run against an empty registry
	s := &server{registry: newRegistry()}
	mustRegister(t, &s.registry, "video-receiver", "0.0.0.1:8080")

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/services/%s", tt.serviceName), nil)
			w := httptest.NewRecorder()

			s.routes().ServeHTTP(w, req)

			// check status code
			expectedCode := http.StatusNotFound
			if w.Code != expectedCode {
				t.Errorf("bad response code, expected: %v but got %v\nbody: %s\n",
					expectedCode, w.Code, w.Body.String())
			}
		})
	}
}

func TestGetServices(t *testing.T) {
	s := &server{registry: newRegistry()}

	// register two instances of one service and one of another
	addresses := map[string][]string{
		"video-receiver": {"0.0.0.1:8080", "0.0.0.2:8080"},
		"video-store":    {"0.0.0.3:8081"},
	}
	want := make(map[string]map[string]svc.Instance) // service name -> address -> instance
	for serviceName, serviceAddresses := range addresses {
		want[serviceName] = make(map[string]svc.Instance)
		for _, address := range serviceAddresses {
			want[serviceName][address] = mustRegister(t, &s.registry, serviceName, address)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/services", nil)
	w := httptest.NewRecorder()

	// make the call
	s.routes().ServeHTTP(w, req)

	// check status code
	expectedCode := http.StatusOK
	if w.Code != expectedCode {
		t.Fatalf("bad response code, expected: %v but got %v\nbody: %s\n",
			expectedCode, w.Code, w.Body.String())
	}

	if got := w.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("bad content type, expected: application/json but got %q", got)
	}

	// check the response shape: every service, each with only its own instances
	var resp map[string]svc.Service
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to unmarshal response into a map of Services: %v", err)
	}

	if len(resp) != len(want) {
		t.Fatalf("bad number of services, expected: %d but got %d\nservices: %v",
			len(want), len(resp), resp)
	}
	for serviceName, instances := range want {
		service, ok := resp[serviceName]
		if !ok {
			t.Errorf("service %s missing from the response", serviceName)
			continue
		}
		if service.Name != serviceName {
			t.Errorf("bad service name, expected: %s but got %s", serviceName, service.Name)
		}
		if len(service.Instances) != len(instances) {
			t.Errorf("bad number of instances for %s, expected: %d but got %d\ninstances: %v",
				serviceName, len(instances), len(service.Instances), service.Instances)
			continue
		}
		for _, instance := range service.Instances {
			if instance != instances[instance.Address] {
				t.Errorf("unexpected instance in %s: %v", serviceName, instance)
			}
		}
	}
}

func TestGetServicesEmpty(t *testing.T) {
	s := &server{registry: newRegistry()}

	req := httptest.NewRequest(http.MethodGet, "/services", nil)
	w := httptest.NewRecorder()

	s.routes().ServeHTTP(w, req)

	// an empty registry is still a 200, not a 404
	expectedCode := http.StatusOK
	if w.Code != expectedCode {
		t.Fatalf("bad response code, expected: %v but got %v\nbody: %s\n",
			expectedCode, w.Code, w.Body.String())
	}

	// an empty object, not null
	if got := strings.TrimSpace(w.Body.String()); got != "{}" {
		t.Errorf("bad body for an empty registry, expected: {} but got %s", got)
	}
}

func TestDeregisterInstance(t *testing.T) {
	s := &server{registry: newRegistry()}

	// register two instances, so the service is still there after one leaves
	testServiceName := "video-receiver"
	leaving := mustRegister(t, &s.registry, testServiceName, "0.0.0.1:8080")
	staying := mustRegister(t, &s.registry, testServiceName, "0.0.0.2:8080")

	req := httptest.NewRequest(
		http.MethodDelete,
		fmt.Sprintf("/services/%s/instances/%s", testServiceName, leaving.ID),
		nil,
	)
	w := httptest.NewRecorder()

	// make the call
	s.routes().ServeHTTP(w, req)

	// check status code
	expectedCode := http.StatusOK
	if w.Code != expectedCode {
		t.Fatalf("bad response code, expected: %v but got %v\nbody: %s\n",
			expectedCode, w.Code, w.Body.String())
	}

	if got := w.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("bad content type, expected: application/json but got %q", got)
	}

	// check the response shape: the instance that left, marked down
	var resp svc.Instance
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to unmarshal response into an Instance: %v", err)
	}
	if resp.ID != leaving.ID {
		t.Errorf("bad instance ID, expected: %s but got %s", leaving.ID, resp.ID)
	}
	if resp.Status != svc.Down {
		t.Errorf("bad instance status, expected: %s but got %s", svc.Down, resp.Status)
	}

	// only the instance that left loses its lease, the other carries on
	if _, err := s.registry.renew(testServiceName, leaving.ID); err == nil {
		t.Errorf("heartbeat accepted for a deregistered instance: %v", leaving)
	}
	if _, err := s.registry.renew(testServiceName, staying.ID); err != nil {
		t.Errorf("heartbeat rejected for an instance that didn't deregister: %v", err)
	}
}

func TestDeregisterInstanceNotFound(t *testing.T) {
	// set up server with two services, so each lookup has something to miss
	s := &server{registry: newRegistry()}
	receiver := mustRegister(t, &s.registry, "video-receiver", "0.0.0.1:8080")
	mustRegister(t, &s.registry, "video-store", "0.0.0.3:8081")

	tests := []struct {
		name        string
		serviceName string
		instanceId  uuid.UUID
	}{
		{"unregistered service", "inference-receiver", receiver.ID},
		{"unknown instance", "video-receiver", uuid.New()},
		{"instance of another service", "video-store", receiver.ID},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(
				http.MethodDelete,
				fmt.Sprintf("/services/%s/instances/%s", tt.serviceName, tt.instanceId),
				nil,
			)
			w := httptest.NewRecorder()

			s.routes().ServeHTTP(w, req)

			// check status code
			expectedCode := http.StatusNotFound
			if w.Code != expectedCode {
				t.Errorf("bad response code, expected: %v but got %v\nbody: %s\n",
					expectedCode, w.Code, w.Body.String())
			}
		})
	}
}

func TestDeregisterInstanceWithBadRequest(t *testing.T) {
	tests := []struct {
		name       string
		instanceId string
	}{
		{"not a uuid", "not-a-uuid"},
		{"truncated uuid", "f81d4fae-7dec"},
	}

	// set up server with the service registered, so only the bad ID can fail the request
	s := &server{registry: newRegistry()}
	mustRegister(t, &s.registry, "video-receiver", "0.0.0.1:8080")

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(
				http.MethodDelete,
				fmt.Sprintf("/services/video-receiver/instances/%s", tt.instanceId),
				nil,
			)
			w := httptest.NewRecorder()

			s.routes().ServeHTTP(w, req)

			// check status code
			expectedCode := http.StatusBadRequest
			if w.Code != expectedCode {
				t.Errorf("bad response code, expected: %v but got %v\nbody: %s\n",
					expectedCode, w.Code, w.Body.String())
			}
		})
	}
}
