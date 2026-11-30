package main

import (
	"bytes"
	"drone-inference/src/internal/svc"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// the purpose is to just test the response shape

func TestRegisterInstance(t *testing.T) {
	s := &server{registry: newRegistry()}

	// build the request and response writer
	testServiceName := "video-receiver"
	testAddress := "0.0.0.1:8080"
	regInstanceReq := svc.RegisterInstanceRequest{Address: testAddress}
	jsonBytes, _ := json.Marshal(regInstanceReq)

	req := httptest.NewRequest(
		http.MethodPost,
		fmt.Sprintf("/services/%s/instances", testServiceName),
		bytes.NewReader(jsonBytes),
	)
	req.Header.Set("Content-Type", "application/json")

	w := httptest.NewRecorder()

	// make the call
	s.routes().ServeHTTP(w, req)

	// check status code
	expectedCode := http.StatusCreated
	if w.Code != expectedCode {
		t.Errorf("bad response code, expected: %v but got %v\nbody: %s\n",
			expectedCode, w.Code, w.Body.String())
	}

	// check the response shape
	var resp svc.Instance
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to unmarshal response into an Instance: %v", err)
	}

	if resp.Address == "" {
		t.Errorf("failed to create the instance, instance: %v", resp)
	}

}

func TestRegisterInstanceWithBadRequest(t *testing.T) {
	// raw JSON, so each body reaches the check its name says
	tests := []struct {
		name      string
		serviceId string
		body      string
		wantErr   bool
	}{
		{"bad field name", "video-receiver", `{"foo": "0.0.0.1:8080"}`, true},
		{"bad json value", "video-receiver", `{"address": 123}`, true},
		{"missing fields", "video-receiver", `{}`, true},
	}

	// set up server
	s := &server{registry: newRegistry()}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(
				http.MethodPost,
				fmt.Sprintf("/services/%s/instances", tt.serviceId),
				strings.NewReader(tt.body),
			)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			s.routes().ServeHTTP(w, req)

			// check status code
			expectedCode := http.StatusBadRequest
			if tt.wantErr {
				if w.Code != expectedCode {
					t.Errorf("bad response code, expected: %v but got %v\nbody: %s\n",
						expectedCode, w.Code, w.Body.String())
				}
				return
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
		instance, err := s.registry.register(testServiceName, address)
		if err != nil {
			t.Fatalf("failed to register %s: %v", address, err)
		}
		want[address] = instance
	}
	if _, err := s.registry.register("video-store", "0.0.0.3:8081"); err != nil {
		t.Fatalf("failed to register video-store: %v", err)
	}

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
		name      string
		serviceId string
	}{
		{"unregistered service", "video-store"},
		{"invalid service name", "Video_Receiver"},
	}

	// set up server with one service, so the lookups don't run against an empty registry
	s := &server{registry: newRegistry()}
	if _, err := s.registry.register("video-receiver", "0.0.0.1:8080"); err != nil {
		t.Fatalf("failed to register video-receiver: %v", err)
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/services/%s", tt.serviceId), nil)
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
	for serviceId, serviceAddresses := range addresses {
		want[serviceId] = make(map[string]svc.Instance)
		for _, address := range serviceAddresses {
			instance, err := s.registry.register(serviceId, address)
			if err != nil {
				t.Fatalf("failed to register %s at %s: %v", serviceId, address, err)
			}
			want[serviceId][address] = instance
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
	for serviceId, instances := range want {
		service, ok := resp[serviceId]
		if !ok {
			t.Errorf("service %s missing from the response", serviceId)
			continue
		}
		if service.Name != serviceId {
			t.Errorf("bad service name, expected: %s but got %s", serviceId, service.Name)
		}
		if len(service.Instances) != len(instances) {
			t.Errorf("bad number of instances for %s, expected: %d but got %d\ninstances: %v",
				serviceId, len(instances), len(service.Instances), service.Instances)
			continue
		}
		for _, instance := range service.Instances {
			if instance != instances[instance.Address] {
				t.Errorf("unexpected instance in %s: %v", serviceId, instance)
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
