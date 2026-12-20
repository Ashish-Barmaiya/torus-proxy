package routing

import (
	"testing"

	"torus-proxy/internal/service"
)

func TestRouter_RootFallback(t *testing.T) {
	root, api, v1 := new(service.Service), new(service.Service), new(service.Service)
	router := NewRouter()
	router.AddRoute("/api/v1", v1)
	router.AddRoute("/", root)
	router.AddRoute("/api", api)

	for _, tc := range []struct {
		path string
		want string
		svc  *service.Service
	}{
		{"/", "/", root},
		{"/about", "/", root},
		{"/docs/setup", "/", root},
		{"/api-status", "/", root},
		{"/api", "/api", api},
		{"/api/", "/api", api},
		{"/api/v10", "/api", api},
		{"/api/v1", "/api/v1", v1},
		{"/api/v1/users", "/api/v1", v1},
		{"", "", nil},
		{"about", "", nil},
		{"*", "", nil},
	} {
		got, svc := router.Route(tc.path)
		if got != tc.want || svc != tc.svc {
			t.Errorf("Route(%q) = (%q, %p), want (%q, %p)",
				tc.path, got, svc, tc.want, tc.svc)
		}
	}
}

func TestRouter_NoImplicitRoot(t *testing.T) {
	router := NewRouter()
	router.AddRoute("/api", new(service.Service))
	for _, path := range []string{"/", "/about", "/api-status"} {
		if got, svc := router.Route(path); got != "" || svc != nil {
			t.Errorf("Route(%q) = (%q, %p), want no match", path, got, svc)
		}
	}
}
