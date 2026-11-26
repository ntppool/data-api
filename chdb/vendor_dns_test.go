package chdb

import (
	"errors"
	"strings"
	"testing"
)

func TestParseVendorZoneKey(t *testing.T) {
	label63 := strings.Repeat("a", 63)
	// 253 characters: "abc." plus five labels of 49 and the dots.
	origin249 := strings.TrimSuffix(strings.Repeat(strings.Repeat("b", 49)+".", 5), ".")

	for _, tc := range []struct{ in, want string }{
		{"abc", "abc.pool.ntp.org"},
		{"ALPHA", "alpha.pool.ntp.org"},
		{"alpha.", "alpha.pool.ntp.org"},
		{"alpha.pool.ntp.org.", "alpha.pool.ntp.org"},
		{"Delta.Pool.NTP.org.", "delta.pool.ntp.org"},
		{"a-b", "a-b.pool.ntp.org"},
		{"0ab", "0ab.pool.ntp.org"},
		{label63, label63 + ".pool.ntp.org"},
		{"echo.vendors.example.net", "echo.vendors.example.net"},
		{"abc." + origin249, "abc." + origin249},
	} {
		got, err := ParseVendorZoneKey(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("ParseVendorZoneKey(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}

	for _, in := range []string{
		"", ".", "..", "ab", "-abc", "abc-", "_country", "a_b",
		"2.alpha.pool.ntp.org", label63 + "a",
		"alpha..", "alpha..pool.ntp.org", "alpha.pool.ntp.org..", ".alpha",
		"alphä", "Kabc", "alpha .pool.ntp.org", "alpha/pool",
		"abcd." + origin249,
		"alpha.-pool.ntp.org",
	} {
		if got, err := ParseVendorZoneKey(in); err == nil {
			t.Errorf("ParseVendorZoneKey(%q) = %q, want an error", in, got)
		}
	}
}

func TestVendorRootServed(t *testing.T) {
	if err := VendorRootServed("alpha.pool.ntp.org"); err != nil {
		t.Errorf("pool.ntp.org: %v", err)
	}
	for _, key := range []string{"alpha.vendors.example.net", "alpha.ntp.org", "alpha.x.pool.ntp.org"} {
		if err := VendorRootServed(key); !errors.Is(err, ErrRootNotServed) {
			t.Errorf("%s: err = %v, want ErrRootNotServed", key, err)
		}
	}
	if v, err := vendorValue("alpha.pool.ntp.org"); err != nil || v != "alpha" {
		t.Errorf("vendorValue = %q, %v; want alpha", v, err)
	}
}
