package storage

import (
	"encoding/json"
	"testing"
)

func TestKindStatsOmitsZeroTimestamps(t *testing.T) {
	data, err := json.Marshal(Stats{Kinds: map[string]KindStats{"log": {}}})
	if err != nil {
		t.Fatal(err)
	}

	var stats struct {
		Kinds map[string]map[string]json.RawMessage `json:"kinds"`
	}
	if err := json.Unmarshal(data, &stats); err != nil {
		t.Fatal(err)
	}
	kind := stats.Kinds["log"]
	for _, field := range []string{"oldest_created", "newest_created", "next_expiry"} {
		if _, ok := kind[field]; ok {
			t.Errorf("zero timestamp field %q was included: %s", field, data)
		}
	}
}
