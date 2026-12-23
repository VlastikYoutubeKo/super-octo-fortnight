package main

import (
	"strings"
	"testing"
)

func TestCategoryMatchesCountry(t *testing.T) {
	cases := []struct {
		name, cc string
		want     bool
	}{
		{"CZ | Movies", "CZ", true},
		{"[PL]: News", "PL", true},
		{"EU: CZECH [1080p]", "CZ", true},
		{"EU: SLOVAKIA [1080p]", "SK", true},
		{"EU: GERMANY SPORTS [1080p]", "DE", true},
		{"EU: POLAND KIDS [1080p]", "PL", true},
		{"EU: UK GENERAL [1080p]", "UK", true},
		{"EU | CZECH ENTERTAIMENT", "CZ", true},
		{"EU | POLAND VIAPLAY XTRA", "PL", true},
		{"EU | UK SKY SPORTS", "UK", true},
		{"EU | SLOVAKIA", "SK", true},
		{"24/7 | GERMANY", "DE", false},
		{"VIP | UFC PPV", "UK", false},
		{"[24/7 O-D]: GERMANY [1080p]", "DE", false}, // on-demand library
		{"EU: GERMANY SPORTS [1080p]", "PL", false},
		{"EU: AUSTRIA [1080p]", "DE", false},
		{"EU: EXYU SLOVENIA [1080p]", "SK", false},
		{"[EXTRA]: UFC", "UK", false},
	}
	for _, c := range cases {
		up := strings.ToUpper(c.name)
		if got := categoryMatchesCountry(up, strings.TrimPrefix(up, "["), c.cc); got != c.want {
			t.Errorf("%q vs %s: got %v want %v", c.name, c.cc, got, c.want)
		}
	}
}
