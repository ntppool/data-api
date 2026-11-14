package server

import "testing"

func TestCORSAllowOrigin(t *testing.T) {
	allow := corsAllowOrigin(corsOrigins)

	tests := []struct {
		origin string
		want   bool
	}{
		{"https://www.ntppool.org", true},
		{"https://manage.ntppool.org", true},
		{"https://a.b.ntppool.org", true},
		{"https://WEB.NTPPOOL.ORG", true},
		{"https://web.beta.grundclock.com", true},
		{"https://x.askdev.grundclock.com", true},
		{"http://localhost:5173", true},
		{"https://ntppool.org", false},
		{"http://manage.ntppool.org", false},
		{"https://evilntppool.org", false},
		{"https://ntppool.org.example.com", false},
		{"https://example.com/.ntppool.org", false},
		{"https://user@x.ntppool.org", false},
		{"https://askdev.grundclock.com", false},
		{"https://other.beta.grundclock.com", false},
		{"http://localhost:9999", false},
		{"null", false},
		{"", false},
	}

	for _, tt := range tests {
		got, ok, err := allow(nil, tt.origin)
		if err != nil {
			t.Fatalf("%q: unexpected error: %s", tt.origin, err)
		}
		if ok != tt.want {
			t.Errorf("%q: allowed = %t, want %t", tt.origin, ok, tt.want)
		}
		if ok && got != tt.origin {
			t.Errorf("%q: allowed origin = %q, want the request origin", tt.origin, got)
		}
	}
}
