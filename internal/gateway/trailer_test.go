package gateway

import "testing"

func TestOutgoingTrailer(t *testing.T) {
	for key, want := range map[string]bool{
		"x-step": true, "x-own-bin": true, "grpc-status-details-bin": false, "Grpc-Status-Details-Bin": false,
	} {
		if name, ok := outgoingTrailer(key); ok != want || name != "Grpc-Trailer-"+key {
			t.Errorf("outgoingTrailer(%q) = %q, %v", key, name, ok)
		}
	}
}
