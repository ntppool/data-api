package server

import (
	"strings"
	"testing"
)

func TestParseDNSAnswersCalc(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want dnsAnswersCalc
	}{
		{"", calcCountry},
		{"country", calcCountry},
		{"zone", calcZone},
	} {
		got, err := parseDNSAnswersCalc(tc.in)
		if err != nil {
			t.Errorf("%q: unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%q: got %v, want %v", tc.in, got, tc.want)
		}
	}

	_, err := parseDNSAnswersCalc("zones")
	if err == nil {
		t.Fatal(`"zones": expected an error`)
	}
	if !strings.Contains(err.Error(), "dns_answers_calc") {
		t.Errorf(`"zones": error %q doesn't mention dns_answers_calc`, err)
	}
}
