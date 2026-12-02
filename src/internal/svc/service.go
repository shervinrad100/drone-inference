package svc

// Shared by the registry and the services that use it: the wire types, errors,
// validation, and config read from env vars.

import (
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"strconv"
	"uuid"
)

type Status string

const (
	Live Status = "live"
	Down Status = "down"
)

var serviceNameRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

type Instance struct {
	ID      uuid.UUID `json:"id"`
	Address string    `json:"address"`
	Status  Status    `json:"status"`
}

type Service struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Instances   []Instance `json:"instances"`
}

type RegisterInstanceRequest struct {
	Address string `json:"address"`
}

type RegisterInstanceResponse struct {
	Instance             Instance `json:"instance"`
	LeaseDurationSeconds int64    `json:"lease_duration_seconds"`
}

var (
	ErrServiceNameNotFound = errors.New("service name not found")
	ErrServiceNameInvalid  = errors.New("invalid service name")
	ErrHostAddressNotFound = errors.New("host address not found")
	ErrHostAddressInvalid  = errors.New("invalid host address")
	ErrInstanceNotFound    = errors.New("instance not found in registry")
	ErrInstanceDown        = errors.New("instance was deregistered")
)

func ValidServiceName(name string) bool {
	return len(name) <= 63 && serviceNameRe.MatchString(name)
}

func ServiceName() (string, error) {
	serviceName := os.Getenv("OTEL_SERVICE_NAME")
	if serviceName == "" {
		return "", ErrServiceNameNotFound
	}
	if !ValidServiceName(serviceName) {
		return "", fmt.Errorf("%w: %s", ErrServiceNameInvalid, serviceName)
	}
	return serviceName, nil
}

// ValidAddress reports whether address is ip:port. Hostnames are rejected: replicas of one compose
// service share a DNS name, so they'd register the same address and replace each other.
func ValidAddress(address string) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	if ip := net.ParseIP(host); ip == nil {
		return false
	}

	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
		return false
	}
	return true
}

// ContainerAddress returns the ip:port with validation
func ContainerAddress() (string, error) {
	ip := os.Getenv("ADVERTISE_IP")
	if ip == "" {
		return "", fmt.Errorf("%w: ADVERTISE_IP is not set", ErrHostAddressNotFound)
	}
	port := os.Getenv("LISTEN_PORT")
	if port == "" {
		return "", fmt.Errorf("%w: LISTEN_PORT is not set", ErrHostAddressNotFound)
	}

	address := net.JoinHostPort(ip, port)
	if !ValidAddress(address) {
		return "", fmt.Errorf("%w: %s", ErrHostAddressInvalid, address)
	}
	return address, nil
}

// TODO make sure each service then adds the serviceName to their logs

// c) Make errors part of the contract too. Write one function that maps errors to status codes:
// - ErrServiceNotFound and ErrInstanceNotFound → 404.
// - A bad address → 400. But register currently wraps the net error without a sentinel, so a handler can't tell bad input from any other failure. Add ErrInValidAddress and return fmt.Errorf("%w: %w", ErrInValidAddress, err).
// - Return errors as JSON {"error": "..."} instead of http.Error's plain text, so the client only has to parse one format.

// 1. Cap the body size: req.Body = http.MaxBytesReader(w, req.Body, 4<<10). If you get a *http.MaxBytesError (check with errors.As), return 413.
// 2. Decode: json.UnmarshalRead(req.Body, &dst, json.RejectUnknownMembers(true)). It reads to EOF, so trailing data fails.
// 3. Classify the error so the message is useful. Everything below is a 400; only the message differs:
//    - errors.Is(err, json.ErrUnknownName) → "unknown field".
//    - *json.SemanticError → use its JSONPointer to name the field with the wrong type.
//    - Anything else → "malformed JSON".
// 4. Check required fields. Neither JSON version has a required tag. Add a Validate() error method to svc.RegisterRequest so the rules sit next to the type. The handler checks that fields are present. The registry still owns what they mean: register keeps its SplitHostPort check, because it can't trust callers.
// 5. Parse path parameters strictly too. Run uuid.Parse(req.PathValue("instanceId")) and return 400 if it fails, before you touch the registry. From then on the registry only ever sees a uuid.UUID, never a raw string.
// 6. Write responses in the right order. Set Content-Type: application/json before WriteHeader, because headers set afterwards are silently dropped. For register, return 201 with Location: /services/{id}/instances/{instanceId}.

// 3. Wire up the data path.
// - inference-receiver and video-store register on startup.
// - video-receiver looks them up and forwards the whole encoded frame.
// - Before frames reach inference-receiver, fix its bug: it spins on any read error other than io.EOF.
