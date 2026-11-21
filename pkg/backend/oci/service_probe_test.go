package oci

import "testing"

func TestServiceProbeHandlerPreservesEmbeddingAndRejectsMalformedRequests(t *testing.T) {
	if handled, _ := HandleServiceProbe([]string{"--version"}); handled {
		t.Fatal("ordinary executable arguments intercepted")
	}
	for _, args := range [][]string{
		{serviceProbeArgument},
		{serviceProbeArgument, "1", "bad-id", "127.0.0.1", "80", "1s"},
		{serviceProbeArgument, "1", "0000000000000000000000000000000000000000000000000000000000000000", "127.0.0.1", "80", "31s"},
	} {
		if handled, code := HandleServiceProbe(args); !handled || code != 2 {
			t.Fatalf("malformed probe accepted: %v, %d", handled, code)
		}
	}
}
