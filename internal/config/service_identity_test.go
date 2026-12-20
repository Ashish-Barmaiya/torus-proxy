package config

import (
	"strings"
	"testing"
)

func TestConfigValidate_ServiceIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, declared, reference, wantField string
	}{
		{"exact", "api", "api", ""},
		{"internal_space", "api v1", "api v1", ""},
		{"case_sensitive", "API", "api", "routes[0].service"},
		{"leading_name", " api", "api", "services[0].name"},
		{"trailing_name", "api ", "api", "services[0].name"},
		{"leading_reference", "api", " api", "routes[0].service"},
		{"trailing_reference", "api", "api ", "routes[0].service"},
		{"both_padded", " api ", " api ", "services[0].name"},
		{"tab", "api", "api\t", "routes[0].service"},
		{"unicode_space", "\u00a0api", "api", "services[0].name"},
		{"blank_name", "   ", "api", "services[0].name"},
		{"blank_reference", "api", "   ", "routes[0].service"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validConfig()
			cfg.Services[0].Name = tc.declared
			cfg.Routes[0].Service = tc.reference
			err := cfg.Validate()
			if tc.wantField == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantField) {
				t.Fatalf("want error identifying %s, got %v", tc.wantField, err)
			}
			if cfg.Services[0].Name != tc.declared || cfg.Routes[0].Service != tc.reference {
				t.Fatal("validation changed a service identifier")
			}
		})
	}
}
