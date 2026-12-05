// Package rpcmethod keeps the methods a gRPC server serves, so that the name of
// a call can become a metric label without letting the caller pick the label.
package rpcmethod

import (
	"sync"

	"google.golang.org/grpc"
)

// Unknown labels a call whose method the server does not serve.
const Unknown = "unknown"

// Set is the full names of the served methods, such as "/pkg.Service/Method".
// The zero value is an empty set that is ready to use.
type Set struct {
	mu    sync.RWMutex
	names map[string]struct{}
}

// Add records every method of the given services and returns their full names.
func (s *Set) Add(services map[string]grpc.ServiceInfo) []string {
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

// Label returns the method itself when the server serves it and Unknown
// otherwise. A client chooses the method of a call, and so it may choose one
// that is not valid UTF-8, which a metric label cannot hold, or a new one on
// every call, which no metric backend can hold.
func (s *Set) Label(method string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if _, ok := s.names[method]; ok {
		return method
	}
	return Unknown
}
