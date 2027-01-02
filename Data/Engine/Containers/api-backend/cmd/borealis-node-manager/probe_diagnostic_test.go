package main

import "testing"

func TestProbeConformanceDiagnostic(t *testing.T) {
	for _, tc := range [][3]string{
		{"private output\nK3s probe conformance failed on trial 3/10: invalid startup sequence private", "3", "probe_sequence"},
		{"K3s probe conformance failed on trial 10/10: evidence reader did not start.", "10", "reader_start"},
		{"K3s probe conformance failed on trial 11/10: private", "unknown", "command"},
		{"K3s probe conformance failed on trial 1/10: private", "1", "trial"},
	} {
		if n, c := probeConformanceFailure(tc[0]); n != tc[1] || c != tc[2] {
			t.Fatal("wrong diagnostic class or non-allowlisted text")
		}
	}
}
