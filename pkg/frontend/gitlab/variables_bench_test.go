package gitlab

import (
	"fmt"
	"testing"
)

func BenchmarkExpandVariables(b *testing.B) {
	for _, size := range []int{100, 1000} {
		b.Run(fmt.Sprintf("variables_%d", size), func(b *testing.B) {
			values := make(map[string]variable, size)
			values["BASE"] = variable{value: "value", expand: true}
			for i := 1; i < size; i++ {
				values[fmt.Sprintf("VAR_%d", i)] = variable{value: "prefix-$BASE-suffix", expand: true}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := expandVariables(values); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	b.Run("deep_chain", func(b *testing.B) {
		values := make(map[string]variable, 100)
		values["V0"] = variable{value: "base", expand: true}
		for i := 1; i < 100; i++ {
			values[fmt.Sprintf("V%d", i)] = variable{value: fmt.Sprintf("$V%d", i-1), expand: true}
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := expandVariables(values); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("cycle", func(b *testing.B) {
		values := map[string]variable{
			"A": {value: "$B", expand: true},
			"B": {value: "$A", expand: true},
		}
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := expandVariables(values); err == nil {
				b.Fatal("expected cycle error")
			}
		}
	})
}
