package main

import "testing"

func TestCleanChannelNameForM3UPipePrefix(t *testing.T) {
	cases := []struct {
		in    string
		strip bool
		want  string
	}{
		{"PL| 4FUN DANCE", true, "4FUN DANCE"},
		{"PL| TV4 FHD", true, "TV4 FHD"},
		{"DE| 3SAT FHD", true, "3SAT FHD"},
		{"UK| BBC PARLIAMENT SD", true, "BBC PARLIAMENT SD"},
		{"CZ| CT :D/ART FHD", true, "CT :D/ART FHD"},
		{"PL: News", true, "News"},
		{"CZ - Nova", true, "Nova"},
		{"PL| TV4 FHD", false, "PL - TV4 FHD"},
		{"4FUN DANCE", true, "4FUN DANCE"},
		{"DSTV| SUPER SPORT CRICKET", true, "SUPER SPORT CRICKET"},
		{"CA| ATN CRICKET PLUS", true, "ATN CRICKET PLUS"},
		{"UK-CA| WILLOW CRICKET", true, "WILLOW CRICKET"},
		{"UK-MY| ASTRO CRICKET", true, "ASTRO CRICKET"},
		{"UK-IN| STAR SPORTS 1", true, "STAR SPORTS 1"},
		{"IN| STAR SPORTS 1 HINDI", true, "STAR SPORTS 1 HINDI"},
		{"UK| CHANNEL | EXTRA", true, "CHANNEL | EXTRA"},
	}
	for _, c := range cases {
		if got := CleanChannelNameForM3U(c.in, c.strip); got != c.want {
			t.Errorf("%q (strip=%v): got %q want %q", c.in, c.strip, got, c.want)
		}
	}
}
