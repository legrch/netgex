// Package rpc is what the parts of the server share about a gRPC call: the name of its
// method and the status it is answered with.
package rpc

import (
	"sync"

	"google.golang.org/grpc"
)

// UnknownMethod labels a call whose method the server does not serve.
const UnknownMethod = "unknown"

// Methods is the full names of the served methods, such as "/pkg.Service/Method".
// The zero value is an empty set that is ready to use.
type Methods struct {
	mu    sync.RWMutex
	names map[string]struct{}
}

// Add records every method of the given services and returns their full names.
func (s *Methods) Add(services map[string]grpc.ServiceInfo) []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.names == nil {
		s.names = make(map[string]struct{})
	}
	var added []string
	for service, info := range services {
		for _, method := range info.Methods {
			name := "/" + service + "/" + method.Name
			s.names[name] = struct{}{}
			added = append(added, name)
		}
	}
	return added
}

// Label returns the method itself when the server serves it and UnknownMethod
// otherwise. A client chooses the method of a call, and so it may choose one
// that is not valid UTF-8, which a metric label cannot hold, or a new one on
// every call, which no metric backend can hold.
func (s *Methods) Label(method string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if _, ok := s.names[method]; ok {
		return method
	}
	return UnknownMethod
}
