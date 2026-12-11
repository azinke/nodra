package gitlab

import (
	"strings"
	"testing"
)

func TestServiceExpansionBoundsRepeatedVariables(t *testing.T) {
	large := strings.Repeat("x", MaxSourceBytes)
	if _, err := expandRunnerValue("$LARGE$LARGE", map[string]string{"LARGE": large}, nil); err == nil {
		t.Fatal("accepted service variable expansion above the size bound")
	}
}

func TestServicePorts(t *testing.T) {
	ports, err := servicePorts([]any{5432, "5433/tcp", "15434:5434"})
	if err != nil {
		t.Fatal(err)
	}
	want := []int{5432, 5433, 5434}
	if len(ports) != len(want) {
		t.Fatalf("ports = %v, want %v", ports, want)
	}
	for i := range want {
		if ports[i] != want[i] {
			t.Fatalf("ports = %v, want %v", ports, want)
		}
	}
	for _, invalid := range []any{[]any{0}, []any{70000}, []any{"udp/udp"}, []string{}, []any{"bad:5434"}} {
		if _, err := servicePorts(invalid); err == nil {
			t.Errorf("accepted invalid ports %#v", invalid)
		}
	}
}
