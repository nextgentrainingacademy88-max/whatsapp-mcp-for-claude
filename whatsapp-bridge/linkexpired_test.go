package main

import (
	"fmt"
	"testing"
	"time"
)

func TestLinkExpired(t *testing.T) {
	past := fmt.Sprintf("%X", time.Now().Add(-time.Hour).Unix())
	future := fmt.Sprintf("%X", time.Now().Add(time.Hour).Unix())
	cases := map[string]bool{
		"https://mmg.whatsapp.net/v/t62/x.enc?ccb=11-4&oh=abc&oe=" + past:   true,
		"https://mmg.whatsapp.net/v/t62/x.enc?ccb=11-4&oh=abc&oe=" + future: false,
		"https://mmg.whatsapp.net/v/t62/x.enc":                              false,
		"https://mmg.whatsapp.net/v/t62/x.enc?oe=zz":                        false,
	}
	for u, want := range cases {
		if got := linkExpired(u); got != want {
			t.Errorf("linkExpired(%q) = %v, want %v", u, got, want)
		}
	}
	if got := extractDirectPathFromURL("https://mmg.whatsapp.net/v/t62/x.enc?ccb=11-4&oe=1"); got != "/v/t62/x.enc?ccb=11-4&oe=1" {
		t.Errorf("direct path lost its query: %q", got)
	}
}
