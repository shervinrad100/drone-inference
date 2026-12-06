package platform

// The config every service reads from env vars at startup. The rest of internal/ takes these
// values as arguments and never reads env vars itself, except NewLogger reading LOG_LEVEL.

import (
	"drone-inference/src/internal/svc"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
)

var (
	ErrServiceNameNotFound = errors.New("service name not found")
	ErrServiceNameInvalid  = errors.New("invalid service name")
	ErrHostAddressNotFound = errors.New("host address not found")
	ErrHostAddressInvalid  = errors.New("invalid host address")
)

// ServiceName returns OTEL_SERVICE_NAME, or an error if it's missing or fails svc.ValidServiceName.
func ServiceName() (string, error) {
	serviceName := os.Getenv("OTEL_SERVICE_NAME")
	if serviceName == "" {
		return "", ErrServiceNameNotFound
	}
	if !svc.ValidServiceName(serviceName) {
		return "", fmt.Errorf("%w: %s", ErrServiceNameInvalid, serviceName)
	}
	return serviceName, nil
}

// ContainerAddress returns ADVERTISE_IP:LISTEN_PORT, the address this instance listens on and
// registers. Each Dockerfile's ENTRYPOINT sets ADVERTISE_IP to the container's IP.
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
	if !svc.ValidAddress(address) {
		return "", fmt.Errorf("%w: %s", ErrHostAddressInvalid, address)
	}
	return address, nil
}

// RegistryURL returns the registry's base URL from REGISTRY_URL, e.g. http://svcregistry:8080
func RegistryURL() (string, error) {
	registryURL := os.Getenv("REGISTRY_URL")
	if registryURL == "" {
		return "", fmt.Errorf("%w: REGISTRY_URL is not set", ErrHostAddressNotFound)
	}

	parsedURL, err := url.Parse(registryURL)
	if err != nil || parsedURL.Scheme == "" || parsedURL.Host == "" {
		return "", fmt.Errorf("%w: REGISTRY_URL=%q, want scheme://host:port", ErrHostAddressInvalid, registryURL)
	}
	return registryURL, nil
}
