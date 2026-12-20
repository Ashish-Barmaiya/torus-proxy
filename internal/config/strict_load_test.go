package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const strictConfigYAML = `apiVersion: v2
server:
  addr: ":8080"
health:
  interval_ms: 5000
  timeout_ms: 1000
  path: /health
services:
  - name: api
    upstreams: ["http://localhost:3001"]
routes:
  - path: /
    service: api
`

func TestLoadConfig_StrictYAML(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
		want string
	}{
		{"top_level", strictConfigYAML + "observabilty: {}\n", "observabilty"},
		{"server", strings.Replace(strictConfigYAML, "server:", "server:\n  adress: bad", 1), "adress"},
		{"health", strings.Replace(strictConfigYAML, "health:", "health:\n  timout_ms: 1", 1), "timout_ms"},
		{"service", strings.Replace(strictConfigYAML, "name: api", "name: api\n    weigth: 3", 1), "weigth"},
		{"route", strictConfigYAML + "    rewritee: true\n", "rewritee"},
		{"tls", strictConfigYAML + "tls: {cert_file: a, key_file: b, min_verison: '1.3'}\n", "min_verison"},
		{"observability", strictConfigYAML + "observability: {enabeld: false}\n", "enabeld"},
		{"second_document", strictConfigYAML + "---\n" + strictConfigYAML, "document"},
		{"empty_second", strictConfigYAML + "---\n", "document"},
		{"invalid_second", strictConfigYAML + "---\n[broken", "document"},
		{"empty_file", "", "empty"},
		{"comments_only", "# no config\n", "empty"},
		{"duplicate_key", strictConfigYAML + "apiVersion: v2\n", "apiVersion"},
		{"single_document", "---\n" + strictConfigYAML + "...\n# trailing comment\n", ""},
		{"explicit_false", strictConfigYAML + "observability: {enabled: false}\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "torus.yaml")
			if err := os.WriteFile(path, []byte(tc.data), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(path)
			if tc.want != "" {
				if err == nil || cfg != nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("want nil config and error containing %q, got config present=%t, err=%v",
						tc.want, cfg != nil, err)
				}
				return
			}
			if err != nil || cfg == nil {
				t.Fatalf("expected valid config, got %v", err)
			}
			if cfg.Observability.EnabledValue() != (tc.name != "explicit_false") {
				t.Fatal("unexpected observability setting")
			}
		})
	}
}

func TestLoadConfig_ShippedExamples(t *testing.T) {
	for _, dir := range []string{"configs", "docker/torus"} {
		files, err := filepath.Glob(filepath.Join("..", "..", dir, "torus*.yaml"))
		if err != nil || len(files) == 0 {
			t.Fatalf("locate examples in %s: count=%d err=%v", dir, len(files), err)
		}
		for _, path := range files {
			if _, err := LoadConfig(path); err != nil {
				t.Errorf("%s: %v", path, err)
			}
		}
	}
}
