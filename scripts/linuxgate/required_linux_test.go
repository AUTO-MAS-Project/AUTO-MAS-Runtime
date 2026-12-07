package main

import (
	"fmt"
	"strings"
	"testing"
)

func TestLinuxVerification_RequiredIntegrationCases(t *testing.T) {
	const prefix = "example.com/runtime/internal/"
	for _, tc := range []struct {
		name, events string
		status       int
		wantPass     bool
	}{
		{"zero", "pass uv Other", 0, false},
		{"skipped", "skip uv Official;pass backend Lifecycle", 0, false},
		{"partial", "pass uv Official;pass uv Lifecycle", 0, false},
		{"process_failed", "pass uv Official;pass backend Lifecycle", 1, false},
		{"all_passed", "pass uv Official;pass backend Lifecycle", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output strings.Builder
			for _, event := range strings.Split(tc.events, ";") {
				fields := strings.Fields(event)
				fmt.Fprintf(&output, "{\"Action\":%q,\"Package\":%q,\"Test\":%q}\n", fields[0], prefix+fields[1], fields[2])
			}
			err := requirePasses(strings.NewReader(output.String()), tc.status, []string{prefix + "uv:Official", prefix + "backend:Lifecycle"})
			if pass := err == nil; pass != tc.wantPass {
				t.Fatalf("got pass=%v, want %v (error: %v)", pass, tc.wantPass, err)
			}
		})
	}
}
