package config

import (
	"fmt"
	"strings"
)

const (
	// DefaultServiceName is the service.name reported when none is configured.
	DefaultServiceName = "telegram-download-golang"
	// DefaultMetricsPath is the path serving Prometheus metrics.
	DefaultMetricsPath = "/metrics"
	// DefaultMetricsPort is the port of the metrics listener.
	DefaultMetricsPort = 9090
)

// ObservabilityConfig configures tracing and metrics.
type ObservabilityConfig struct {
	// ServiceName is reported as the service.name resource attribute.
	ServiceName string
	// OTLPEndpoint is the OTLP gRPC trace collector as host:port. Empty
	// disables trace export, so tracing is a no-op.
	OTLPEndpoint string
	// MetricsPath serves Prometheus metrics; empty disables metrics.
	MetricsPath string
	// MetricsAddress is the bind address of the metrics listener; empty
	// means the API's address.
	MetricsAddress string
	// MetricsPort is the port of the metrics listener, which serves only
	// MetricsPath. 0 serves the metrics path on the API port instead.
	MetricsPort int
}

// SeparateMetricsListener reports whether metrics are served on their own
// listener rather than on the API port.
func (c *ObservabilityConfig) SeparateMetricsListener() bool {
	return c.MetricsPath != "" && c.MetricsPort != 0
}

func (c *ObservabilityConfig) validate() error {
	if c.ServiceName == "" {
		return fmt.Errorf("observability service name cannot be empty")
	}
	// The OTLP exporter speaks gRPC and expects host:port without a scheme.
	if strings.HasPrefix(c.OTLPEndpoint, "http://") || strings.HasPrefix(c.OTLPEndpoint, "https://") {
		return fmt.Errorf("OTLP endpoint must be host:port without http:// or https://")
	}
	if c.MetricsPath != "" && !strings.HasPrefix(c.MetricsPath, "/") {
		return fmt.Errorf("metrics path must start with /")
	}
	if c.MetricsPort < 0 || c.MetricsPort > 65535 {
		return fmt.Errorf("metrics port must be between 0 (the API port) and 65535")
	}
	return nil
}
