package clientaddr

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
)

func request(remote string, headers ...string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	r.RemoteAddr = remote
	for i := 0; i < len(headers); i += 2 {
		r.Header.Add(headers[i], headers[i+1])
	}
	return r
}

func TestSources(t *testing.T) {
	const xff, fly = "X-Forwarded-For", "Fly-Client-IP"
	for name, tt := range map[string]struct {
		source  Source
		request *http.Request
		want    string // empty for none
	}{
		"no proxy":                    {Forwarded(0), request("203.0.113.7:4711"), "203.0.113.7"},
		"no proxy, a claim":           {Forwarded(0), request("203.0.113.7:4711", xff, "198.51.100.1"), "203.0.113.7"},
		"one proxy":                   {Forwarded(1), request("10.0.0.1:1", xff, "203.0.113.7"), "203.0.113.7"},
		"one proxy, a claim":          {Forwarded(1), request("10.0.0.1:1", xff, "198.51.100.1, 203.0.113.7"), "203.0.113.7"},
		"a claim on its own line":     {Forwarded(1), request("10.0.0.1:1", xff, "198.51.100.1", xff, "203.0.113.7"), "203.0.113.7"},
		"two proxies":                 {Forwarded(2), request("10.0.0.1:1", xff, "198.51.100.1,203.0.113.7, 10.0.0.2"), "203.0.113.7"},
		"past the first proxy":        {Forwarded(2), request("10.0.0.1:1", xff, "203.0.113.7"), ""},
		"past every proxy":            {Forwarded(1), request("203.0.113.7:4711"), ""},
		"empty entries":               {Forwarded(1), request("10.0.0.1:1", xff, " , 203.0.113.7 ,"), "203.0.113.7"},
		"an entry with a port":        {Forwarded(1), request("10.0.0.1:1", xff, "203.0.113.7:55"), "203.0.113.7"},
		"an entry that is no address": {Forwarded(1), request("10.0.0.1:1", xff, "203.0.113.7, unknown"), ""},
		"a header":                    {Header(fly), request("10.0.0.1:1", fly, " 2001:db8::1"), "2001:db8::1"},
		"no header":                   {Header(fly), request("10.0.0.1:1"), ""},
		"the header twice":            {Header(fly), request("10.0.0.1:1", fly, "203.0.113.7", fly, "198.51.100.1"), ""},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := tt.source(tt.request)
			assert.Equal(t, tt.want != "", ok)
			if ok {
				assert.Equal(t, tt.want, got.String())
			}
		})
	}
	assert.Panics(t, func() { Forwarded(-1) })
}

func TestParse(t *testing.T) {
	for text, want := range map[string]string{
		"203.0.113.7": "203.0.113.7", "203.0.113.7:80": "203.0.113.7",
		"::ffff:203.0.113.7": "203.0.113.7", "[2001:db8::1]:80": "2001:db8::1", "fe80::1%en0": "fe80::1",
		"": "", "localhost:80": "", "203.0.113": "", "[2001:db8::1]": "",
	} {
		got, ok := Parse(text)
		assert.Equal(t, want != "", ok, text)
		if ok {
			assert.Equal(t, want, got.String(), text)
		}
	}
}

func TestKey(t *testing.T) {
	assert.Equal(t, Unknown, Key(t.Context()))
	_, known := FromContext(NewContext(t.Context(), netip.Addr{}))
	assert.False(t, known)

	for text, want := range map[string]string{
		"203.0.113.7":          "203.0.113.7",
		"::ffff:203.0.113.7":   "203.0.113.7",
		"2001:db8:1:2:3:4:5:6": "2001:db8:1:2::/64",
		"2001:db8:1:2:ffff::1": "2001:db8:1:2::/64",
		"2001:db8:1:3::1":      "2001:db8:1:3::/64",
		"fe80::1%en0":          "fe80::/64",
	} {
		assert.Equal(t, want, Key(NewContext(t.Context(), netip.MustParseAddr(text))), text)
	}
}
