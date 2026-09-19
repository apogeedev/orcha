package dispatch

import (
	"strings"
	"testing"
)

func TestDefaultOpencodeCorrelationIDIsUniquePerSpawn(t *testing.T) {
	t.Parallel()

	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		id := defaultOpencodeCorrelationID("orcha-abc")
		if !strings.HasPrefix(id, "orcha-orcha-abc-") {
			t.Fatalf("id %q missing card prefix", id)
		}
		if seen[id] {
			t.Fatalf("duplicate correlation ID %q: re-spawns of one card must not collide", id)
		}
		seen[id] = true
	}
}
