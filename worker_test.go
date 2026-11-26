package main

import (
	"strconv"
	"testing"
)

// What people type to join by hand: the join page's address straight from the main
// computer's screen, with or without http://, a path, another Potluck port, or nothing.
func TestParseMainAddr(t *testing.T) {
	link := strconv.Itoa(portLink)
	for in, want := range map[string]string{
		"":                                      "",
		"   ":                                   "",
		"192.168.1.20":                          "192.168.1.20:" + link,
		" 192.168.1.20 ":                        "192.168.1.20:" + link,
		"http://192.168.1.20:" + itoa(portJoin): "192.168.1.20:" + link,
		"HTTP://192.168.1.20:" + itoa(portJoin) + "/": "192.168.1.20:" + link,
		"https://192.168.1.20/join?x=1":               "192.168.1.20:" + link,
		"192.168.1.20:" + itoa(portUI):                "192.168.1.20:" + link,
		"192.168.1.20:" + itoa(portChat) + "/v1":      "192.168.1.20:" + link,
		"192.168.1.20:" + itoa(portShare):             "192.168.1.20:" + link,
		"192.168.1.20:" + link:                        "192.168.1.20:" + link,
		"192.168.1.20:9000":                           "192.168.1.20:9000",
		"192.168.1.20:":                               "192.168.1.20:" + link,
		"192.168.1.20:abc":                            "192.168.1.20:" + link,
		"mac-mini.local":                              "mac-mini.local:" + link,
		"http://mac-mini.local:" + itoa(portJoin):     "mac-mini.local:" + link,
		"fe80::1":   "[fe80::1]:" + link,
		"[fe80::1]": "[fe80::1]:" + link,
		"http://[fe80::1]:" + itoa(portJoin) + "/": "[fe80::1]:" + link,
		"[fd7a:115c::5]:" + link:                   "[fd7a:115c::5]:" + link,
		"100.101.102.103":                          "100.101.102.103:" + link,
	} {
		if got := parseMainAddr(in); got != want {
			t.Errorf("parseMainAddr(%q) = %q, want %q", in, got, want)
		}
	}
}
