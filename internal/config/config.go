package config

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const CurrentAPIVersion = "v2"

type Config struct {
	APIVersion    string              `yaml:"apiVersion"`
	Server        ServerConfig        `yaml:"server"`
	HealthCheck   HealthCheckConfig   `yaml:"health"`
	Services      []ServiceConfig     `yaml:"services"`
	Routes        []RouteConfig       `yaml:"routes"`
	Tls           *TlsConfig          `yaml:"tls"`
	Observability ObservabilityConfig `yaml:"observability"`
}

type ServerConfig struct {
	Addr string `yaml:"addr"`
}

type HealthCheckConfig struct {
	IntervalMs int    `yaml:"interval_ms"`
	TimeoutMs  int    `yaml:"timeout_ms"`
	Path       string `yaml:"path"`
}

type ServiceConfig struct {
	Name      string   `yaml:"name"`
	Upstreams []string `yaml:"upstreams"`
}

type RouteConfig struct {
	Path    string `yaml:"path"`
	Service string `yaml:"service"`
}

type TlsConfig struct {
	CertFile   string `yaml:"cert_file"`
	KeyFile    string `yaml:"key_file"`
	MinVersion string `yaml:"min_version,omitempty"` // defaults to TLS 1.2 if not specified
}

type ObservabilityConfig struct {
	Enabled *bool `yaml:"enabled,omitempty"`
}

func (c ObservabilityConfig) EnabledValue() bool {
	if c.Enabled == nil {
		return true
	}
	return *c.Enabled
}

// ValidateDurations checks milliseconds before conversion can overflow.
func (h HealthCheckConfig) ValidateDurations() error {
	const maxMS = math.MaxInt64 / int64(time.Millisecond)
	if h.IntervalMs <= 0 {
		return fmt.Errorf("health.interval_ms must be greater than 0")
	}
	if int64(h.IntervalMs) > maxMS {
		return fmt.Errorf("health.interval_ms must not exceed %d", maxMS)
	}
	if h.TimeoutMs <= 0 {
		return fmt.Errorf("health.timeout_ms must be greater than 0")
	}
	if int64(h.TimeoutMs) > maxMS {
		return fmt.Errorf("health.timeout_ms must not exceed %d", maxMS)
	}
	if h.TimeoutMs > h.IntervalMs {
		return fmt.Errorf("health.timeout_ms cannot be greater than health.interval_ms")
	}
	return nil
}

func (h HealthCheckConfig) Interval() time.Duration {
	return time.Duration(h.IntervalMs) * time.Millisecond
}

func (h HealthCheckConfig) Timeout() time.Duration {
	return time.Duration(h.TimeoutMs) * time.Millisecond
}

// Validate config file
func (c *Config) Validate() error {
	// Server
	if strings.TrimSpace(c.Server.Addr) == "" {
		return fmt.Errorf("server.addr must not be empty")
	}

	if err := c.HealthCheck.ValidateDurations(); err != nil {
		return err
	}

	if strings.TrimSpace(c.HealthCheck.Path) == "" {
		return fmt.Errorf("health.path must not be empty")
	}

	if !strings.HasPrefix(c.HealthCheck.Path, "/") {
		return fmt.Errorf("health.path must start with '/'")
	}

	// Services
	if len(c.Services) == 0 {
		return fmt.Errorf("at least one service must be configured")
	}

	seenServices := make(map[string]struct{})

	for i, svc := range c.Services {
		name := strings.TrimSpace(svc.Name)

		if name == "" {
			return fmt.Errorf("services[%d].name must not be empty", i)
		}
		if name != svc.Name {
			return fmt.Errorf("services[%d].name must not contain leading or trailing whitespace", i)
		}

		if _, exists := seenServices[name]; exists {
			return fmt.Errorf("duplicate service name %q", name)
		}

		seenServices[name] = struct{}{}

		if len(svc.Upstreams) == 0 {
			return fmt.Errorf(
				"services[%d].upstreams must contain at least one upstream",
				i,
			)
		}

		for j, upstream := range svc.Upstreams {
			if strings.TrimSpace(upstream) == "" {
				return fmt.Errorf(
					"services[%d].upstreams[%d] must not be empty",
					i,
					j,
				)
			}

			u, err := url.ParseRequestURI(upstream)
			if err != nil {
				return fmt.Errorf(
					"services[%d].upstreams[%d]: invalid URL: %w",
					i,
					j,
					err,
				)
			}

			switch u.Scheme {
			case "http", "https":
			default:
				return fmt.Errorf(
					"services[%d].upstreams[%d]: unsupported URL scheme %q",
					i,
					j,
					u.Scheme,
				)
			}

			host := u.Hostname()
			port := u.Port()

			if host == "" {
				return fmt.Errorf(
					"services[%d].upstreams[%d]: missing host",
					i,
					j,
				)
			}

			if port == "" {
				return fmt.Errorf(
					"services[%d].upstreams[%d]: missing port",
					i,
					j,
				)
			}

			portNum, err := strconv.Atoi(port)
			if err != nil {
				return fmt.Errorf(
					"services[%d].upstreams[%d]: invalid port %q",
					i,
					j,
					port,
				)
			}

			if portNum < 1 || portNum > 65535 {
				return fmt.Errorf(
					"services[%d].upstreams[%d]: port %d out of range",
					i,
					j,
					portNum,
				)
			}
		}
	}

	// Routes
	if len(c.Routes) == 0 {
		return fmt.Errorf("at least one route must be configured")
	}

	seenPaths := make(map[string]struct{})

	for i, route := range c.Routes {
		trimmed := strings.TrimSpace(route.Path)
		if trimmed == "" {
			return fmt.Errorf("routes[%d].path must not be empty", i)
		}
		if trimmed != route.Path {
			return fmt.Errorf("routes[%d].path must not contain leading or trailing whitespace", i)
		}
		if !strings.HasPrefix(route.Path, "/") {
			return fmt.Errorf("routes[%d].path must start with '/'", i)
		}

		// Preserve the exact path used for routing when checking duplicates.
		if _, exists := seenPaths[route.Path]; exists {
			return fmt.Errorf("duplicate route path %q", route.Path)
		}
		seenPaths[route.Path] = struct{}{}

		serviceName := strings.TrimSpace(route.Service)

		if serviceName == "" {
			return fmt.Errorf("routes[%d].service must not be empty", i)
		}
		if serviceName != route.Service {
			return fmt.Errorf("routes[%d].service must not contain leading or trailing whitespace", i)
		}

		if _, exists := seenServices[serviceName]; !exists {
			return fmt.Errorf(
				"routes[%d].service %q does not exist",
				i,
				serviceName,
			)
		}
	}

	// TLS
	if c.Tls != nil {
		if strings.TrimSpace(c.Tls.CertFile) == "" {
			return fmt.Errorf("tls.cert_file must not be empty")
		}

		if strings.TrimSpace(c.Tls.KeyFile) == "" {
			return fmt.Errorf("tls.key_file must not be empty")
		}

		switch c.Tls.MinVersion {
		case "", "1.2", "1.3":
		default:
			return fmt.Errorf(
				"tls.min_version must be one of: 1.2, 1.3",
			)
		}
	}

	return nil
}

func (t *TlsConfig) LoadTlsConfig() (*tls.Config, error) {
	if t == nil {
		return nil, nil
	}

	cert, err := tls.LoadX509KeyPair(t.CertFile, t.KeyFile)
	if err != nil {
		return nil, err
	}

	var minVersion uint16
	switch t.MinVersion {
	case "", "1.2":
		minVersion = tls.VersionTLS12
	case "1.3":
		minVersion = tls.VersionTLS13
	default:
		return nil, fmt.Errorf("unsupported or invalid TLS version: %s (only 1.2 and 1.3 are allowed)", t.MinVersion)
	}

	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   minVersion,
	}, nil
}

func LoadConfig(path string) (*Config, error) {
	file, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	decoder := yaml.NewDecoder(bytes.NewReader(file))
	decoder.KnownFields(true)

	var config Config
	if err := decoder.Decode(&config); err == io.EOF {
		return nil, fmt.Errorf("empty configuration file")
	} else if err != nil {
		return nil, fmt.Errorf("decode configuration: %w", err)
	}

	// A second document, even an empty one, must never be silently ignored.
	var extra yaml.Node
	if err := decoder.Decode(&extra); err == nil {
		return nil, fmt.Errorf("expected a single YAML document")
	} else if err != io.EOF {
		return nil, fmt.Errorf("invalid YAML after first document: %w", err)
	}

	// Validate the configuration schema version
	switch config.APIVersion {
	case CurrentAPIVersion:
		// Supported configuration schema

	default:
		return nil, fmt.Errorf(
			"unsupported config api version %q (expected %q)",
			config.APIVersion,
			CurrentAPIVersion,
		)
	}

	if err := config.Validate(); err != nil {
		return nil, err
	}

	return &config, nil
}
