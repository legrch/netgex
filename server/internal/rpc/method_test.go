package rpc

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc"
)

func TestMethods(t *testing.T) {
	var methods Methods
	assert.Equal(t, UnknownMethod, methods.Label("/a.B/C"), "an empty set knows a method")

	added := methods.Add(map[string]grpc.ServiceInfo{"a.B": {Methods: []grpc.MethodInfo{{Name: "C"}, {Name: "D"}}}})

	assert.ElementsMatch(t, []string{"/a.B/C", "/a.B/D"}, added)
	assert.Equal(t, "/a.B/C", methods.Label("/a.B/C"))
	for _, method := range []string{"/a.B/E", "a.B/C", "", "/a.B/\xff"} {
		assert.Equal(t, UnknownMethod, methods.Label(method), "%q", method)
	}
}
