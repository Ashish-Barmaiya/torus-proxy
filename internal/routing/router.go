package routing

import (
	"strings"
	"torus-proxy/internal/service"
)

type Router struct {
	routes map[string]*service.Service
}

func NewRouter() *Router {
	return &Router{
		routes: make(map[string]*service.Service),
	}
}

func (r *Router) AddRoute(path string, svc *service.Service) {
	r.routes[path] = svc
}

// Route returns the longest matching path prefix on a segment boundary.
// A configured root route matches any path beginning with '/'.
func (r *Router) Route(path string) (string, *service.Service) {
	var bestMatch string
	var bestSvc *service.Service

	for prefix, svc := range r.routes {
		if len(prefix) <= len(bestMatch) || !strings.HasPrefix(path, prefix) {
			continue
		}
		if prefix != "/" && len(path) > len(prefix) && path[len(prefix)] != '/' {
			continue
		}
		bestMatch, bestSvc = prefix, svc
	}

	return bestMatch, bestSvc
}
