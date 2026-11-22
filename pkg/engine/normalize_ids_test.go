package engine

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/workflow"
)

func TestNormalizePreservesFingerprintEncoding(t *testing.T) {
	ids := []string{strings.Repeat("1", 32), strings.Repeat("a", 32), strings.Repeat("f", 32)}
	for _, data := range []string{
		"no generated IDs", ids[0], ids[0] + ids[1], "prefix" + ids[0] + "suffix",
		`{"script":"echo ` + ids[2] + `", "cache":"build-` + ids[1] + `"}`,
		"f" + ids[0] + "ffff" + ids[1] + "000", strings.Repeat("0", 1000) + ids[2],
	} {
		original := []byte(data)
		previous := original
		for _, id := range ids {
			previous = bytes.ReplaceAll(previous, []byte(id), []byte(generatedRunIDMarker))
		}
		current := NormalizeRunIDs(original, ids)
		if !bytes.Equal(previous, current) {
			t.Fatalf("normalized %q, want %q", current, previous)
		}
		if string(original) != data {
			t.Fatal("normalization mutated caller data")
		}
	}
	data := []byte("nothing matches")
	if result := NormalizeRunIDs(data, append(ids, "invalid", "")); &result[0] != &data[0] {
		t.Fatal("unmatched input was copied")
	}
}

func TestNormalizePreservesOverlappingIdentityOrder(t *testing.T) {
	first, second := strings.Repeat("a", 31)+"b", strings.Repeat("a", 32)
	data := []byte(second + "b")
	for _, ids := range [][]string{{first, second}, {second, first}} {
		want := data
		for _, id := range ids {
			want = bytes.ReplaceAll(want, []byte(id), []byte(generatedRunIDMarker))
		}
		if got := NormalizeRunIDs(data, ids); !bytes.Equal(got, want) {
			t.Fatalf("normalized %q, want %q", got, want)
		}
	}
}

func FuzzNormalizeMatchesPreviousEncoding(f *testing.F) {
	f.Add("plain text", "1234567890abcdef1234567890abcdef")
	f.Add(strings.Repeat("a", 100), strings.Repeat("a", 32))
	f.Fuzz(func(t *testing.T, data, id string) {
		if !workflow.ValidRunID(id) {
			return
		}
		want := bytes.ReplaceAll([]byte(data), []byte(id), []byte(generatedRunIDMarker))
		if got := NormalizeRunIDs([]byte(data), []string{id}); !bytes.Equal(got, want) {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

func FuzzNormalizeMultipleIDsMatchesPreviousEncoding(f *testing.F) {
	f.Add(strings.Repeat("a", 32)+"b", strings.Repeat("a", 31)+"b", strings.Repeat("a", 32))
	f.Add("prefix1234567890abcdef1234567890abcdefsuffix", "1234567890abcdef1234567890abcdef", strings.Repeat("b", 32))
	f.Fuzz(func(t *testing.T, data, first, second string) {
		if !workflow.ValidRunID(first) || !workflow.ValidRunID(second) {
			return
		}
		ids := []string{first, second}
		want := []byte(data)
		for _, id := range ids {
			want = bytes.ReplaceAll(want, []byte(id), []byte(generatedRunIDMarker))
		}
		if got := NormalizeRunIDs([]byte(data), ids); !bytes.Equal(got, want) {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

// Run: go test ./pkg/engine -run '^$' -bench BenchmarkRunIDNormalization -benchmem
func BenchmarkRunIDNormalization(b *testing.B) {
	for _, count := range []int{1, 129} {
		ids := make([]string, count)
		for index := range ids {
			ids[index] = fmt.Sprintf("%032x", index+1)
		}
		for _, kind := range []string{"script", "hexadecimal"} {
			text := "x"
			if kind == "hexadecimal" {
				text = "f"
			}
			data := []byte(strings.Repeat(text, 1<<20) + ids[0])
			for _, implementation := range []string{"previous", "single-pass"} {
				b.Run(fmt.Sprintf("%s/ids=%d/%s", kind, count, implementation), func(b *testing.B) {
					b.ReportAllocs()
					b.SetBytes(int64(len(data)))
					for b.Loop() {
						if implementation == "single-pass" {
							_ = NormalizeRunIDs(data, ids)
						} else {
							result := data
							for _, id := range ids {
								result = bytes.ReplaceAll(result, []byte(id), []byte(generatedRunIDMarker))
							}
						}
					}
				})
			}
		}
	}
}
