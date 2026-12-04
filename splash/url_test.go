package splash

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSplash_SwaggerURL(t *testing.T) {
	for address, want := range map[string]string{
		":8080":          "http://localhost:8080/swagger",
		"0.0.0.0:8080":   "http://localhost:8080/swagger",
		"[::]:8080":      "http://localhost:8080/swagger",
		"127.0.0.1:8080": "http://127.0.0.1:8080/swagger",
		"[::1]:8080":     "http://[::1]:8080/swagger",
		"api.example:80": "http://api.example:80/swagger",
	} {
		out := NewSplash(WithHTTPAddress(address), WithSwaggerBasePath("/")).String()
		assert.Contains(t, out, want, "address %s", address)
	}
}
