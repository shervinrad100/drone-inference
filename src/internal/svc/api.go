package svc

// The service registry's API: the JSON types and validation rules that svcregistry (the server)
// and client.go both use.

import (
	"net"
	"regexp"
	"strconv"
	"uuid"
)

type Status string

const (
	Live Status = "live"
	Down Status = "down"
)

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

// The registry's plain-text reason for each 409, shared so the client can tell them apart.
const (
	ReasonInstanceDown              = "instance down"
	ReasonInstanceIdTaken           = "instance id taken"
	ReasonInstanceAlreadyRegistered = "instance already registered"
)

var serviceNameRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// ValidServiceName reports whether name is lowercase letters, digits and '-', at most 63
// characters. The registry, the logger's service.name and the logs.<service> Kafka topics all use
// this rule.
func ValidServiceName(name string) bool {
	return len(name) <= 63 && serviceNameRe.MatchString(name)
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
