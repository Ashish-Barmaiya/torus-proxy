package config

import (
	"strings"
	"testing"
)

func TestConfigValidate_RoutePath(t *testing.T) {
	for _, tc := range []struct {
		name, path, want string
	}{
		{"root", "/", ""},
		{"nested", "/api/v1", ""},
		{"unicode", "/café", ""},
		{"internal_space", "/team alpha", ""},
		{"trailing_slash", "/api/", ""},
		{"repeated_slash", "/api//users", ""},
		{"literal_question_mark", "/what?", ""},
		{"literal_hash", "/item#1", ""},
		{"empty", "", "must not be empty"},
		{"blank", " \t", "must not be empty"},
		{"relative", "api", "must start with '/'"},
		{"relative_nested", "api/v1", "must start with '/'"},
		{"absolute_url", "https://example.org/api", "must start with '/'"},
		{"leading_space", " /api", "whitespace"},
		{"trailing_space", "/api ", "whitespace"},
		{"trailing_tab", "/api\t", "whitespace"},
		{"unicode_space", "/api\u00a0", "whitespace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validConfig()
			cfg.Routes[0].Path = "/existing"
			cfg.Routes = append(cfg.Routes, RouteConfig{Path: tc.path, Service: "api"})
			err := cfg.Validate()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("validate %q: %v", tc.path, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "routes[1].path") ||
				!strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want routes[1].path error containing %q, got %v", tc.want, err)
			}
			if cfg.Routes[1].Path != tc.path {
				t.Fatalf("validation changed %q to %q", tc.path, cfg.Routes[1].Path)
			}
		})
	}
}

func TestConfigValidate_RoutePathDuplicates(t *testing.T) {
	cfg := validConfig()
	cfg.Routes[0].Path = "/api"
	cfg.Routes = append(cfg.Routes, RouteConfig{Path: "/api/", Service: "api"})
	if err := cfg.Validate(); err != nil {
		t.Fatalf("distinct paths: %v", err)
	}
	cfg.Routes[1].Path = "/api"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "duplicate route path") {
		t.Fatalf("expected duplicate route path error, got %v", err)
	}
}
