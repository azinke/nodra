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
