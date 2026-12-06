package main

// The HTTP API: the routes and their handlers. Each handler parses the request, calls the registry
// (registry.go) and writes the response.

import (
	"drone-inference/src/internal/svc"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"
	"uuid"
)

type server struct {
	registry Registry
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()

	// endpoints
	mux.HandleFunc("GET /services", s.getServices)
	mux.HandleFunc("GET /services/{serviceName}", s.getServiceById)
	mux.HandleFunc("PUT /services/{serviceName}/instances/{instanceId}", s.registerInstance)
	mux.HandleFunc("PUT /services/{serviceName}/instances/{instanceId}/lease", s.renewLease)
	mux.HandleFunc("DELETE /services/{serviceName}/instances/{instanceId}", s.deregisterInstance)

	return mux
}

// registerInstance registers an instance under the ID it chose (201). An ID that's already
// registered gets a 409 whose reason says why: already registered at this address, taken by
// another address, or down. It doesn't renew the lease: that's renewLease.
func (s *server) registerInstance(w http.ResponseWriter, req *http.Request) {
	// get the parameters from path
	serviceName := req.PathValue("serviceName")
	instanceId, err := uuid.Parse(req.PathValue("instanceId"))
	if err != nil {
		slog.Error("failed to unmarshal request instanceId", "err", err)
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	// deal with the body
	// make sure PUT body is limited
	req.Body = http.MaxBytesReader(w, req.Body, 4<<10)
	// unmarshal request
	var regInstanceReq svc.RegisterInstanceRequest
	if err := json.UnmarshalRead(req.Body, &regInstanceReq, json.RejectUnknownMembers(true)); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			http.Error(w, "bad request", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	// execute logic
	instance, err := s.registry.register(serviceName, instanceId, regInstanceReq.Address)
	if err != nil {
		switch {
		case errors.Is(err, ErrInvalidAddress), errors.Is(err, ErrInvalidServiceName), errors.Is(err, ErrInvalidInstanceId):
			http.Error(w, "bad request", http.StatusBadRequest)
		case errors.Is(err, ErrInstanceAlreadyRegistered):
			http.Error(w, svc.ReasonInstanceAlreadyRegistered, http.StatusConflict)
		case errors.Is(err, ErrInstanceDown):
			http.Error(w, svc.ReasonInstanceDown, http.StatusConflict)
		case errors.Is(err, ErrInstanceIdTaken):
			http.Error(w, svc.ReasonInstanceIdTaken, http.StatusConflict)
		default:
			slog.Error("failed to register instance", "err", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
		}
		return
	}

	w.Header().Set("Location", fmt.Sprintf("/services/%s/instances/%s", serviceName, instance.ID))
	writeJSON(w, http.StatusCreated, svc.RegisterInstanceResponse{
		Instance:             instance,
		LeaseDurationSeconds: int64(TTL / time.Second),
	})
}

// renewLease extends an instance's lease (200). Instances send it as their heartbeat. A 404 means
// the registry has forgotten the instance, so it has to register again.
func (s *server) renewLease(w http.ResponseWriter, req *http.Request) {
	serviceName := req.PathValue("serviceName")
	instanceId, err := uuid.Parse(req.PathValue("instanceId"))
	if err != nil {
		slog.Error("failed to unmarshal request instanceId", "err", err)
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	instance, err := s.registry.renew(serviceName, instanceId)
	if err != nil {
		switch {
		case errors.Is(err, ErrInstanceDown):
			http.Error(w, svc.ReasonInstanceDown, http.StatusConflict)
		case errors.Is(err, ErrInstanceNotFound), errors.Is(err, ErrServiceNotFound):
			http.Error(w, "service or instance not found", http.StatusNotFound)
		default:
			slog.Error("failed to renew instance lease", "err", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
		}
		return
	}

	writeJSON(w, http.StatusOK, svc.RegisterInstanceResponse{
		Instance:             instance,
		LeaseDurationSeconds: int64(TTL / time.Second),
	})
}

func (s *server) getServiceById(w http.ResponseWriter, req *http.Request) {
	serviceName := req.PathValue("serviceName")
	service, ok := s.registry.lookup(serviceName)
	if !ok {
		http.Error(w, "service not found", http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, service)
}

func (s *server) getServices(w http.ResponseWriter, req *http.Request) {
	writeJSON(w, http.StatusOK, s.registry.list())
}

func (s *server) deregisterInstance(w http.ResponseWriter, req *http.Request) {
	serviceName := req.PathValue("serviceName")
	instanceId, err := uuid.Parse(req.PathValue("instanceId"))
	if err != nil {
		slog.Error("failed to unmarshal request instanceId", "err", err)
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	instance, err := s.registry.deregister(serviceName, instanceId)
	if err != nil {
		if errors.Is(err, ErrInstanceNotFound) || errors.Is(err, ErrServiceNotFound) {
			http.Error(w, "service or instance not found", http.StatusNotFound)
			return
		}
		slog.Error("failed to deregister instance", "err", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, instance)
}

// writeJSON sends value as JSON with the given status code. Set any other header, such as
// Location, before calling it: headers set after WriteHeader are dropped.
func writeJSON(w http.ResponseWriter, status int, value any) {
	resp, err := json.Marshal(value)
	if err != nil {
		slog.Error("failed to marshal response", "err", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if _, err := w.Write(resp); err != nil {
		slog.Debug("failed to write response", "err", err)
	}
}
