package monitor

import (
	"context"
	"sync"
	"testing"
)

// APL-681: the caller's data map is never written to or retained. Before the
// fix, source_file/line/func were written into the caller's map, so emitting
// one map from two goroutines was a concurrent map write (go test -race, and
// often a hard "concurrent map writes" crash even without it).

func TestEmitSameMapConcurrently(t *testing.T) {
	rec := recording(t)
	shared := map[string]any{"user": "u1", "count": 1}

	const n = 50
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(4)
		go func() { defer wg.Done(); Info(context.Background(), "test.shared", shared) }()
		go func() { defer wg.Done(); Warn(context.Background(), "test.shared", shared) }()
		go func() { defer wg.Done(); Error(context.Background(), "test.shared", shared) }()
		go func() { defer wg.Done(); Emit(context.Background(), "test.shared", shared) }()
	}
	wg.Wait()

	if got := len(rec.Named("test.shared")); got != 4*n {
		t.Fatalf("recorded %d events, want %d", got, 4*n)
	}
	if len(shared) != 2 {
		t.Fatalf("caller's map was modified: %v", shared)
	}
	for _, k := range []string{"source_file", "source_line", "source_func"} {
		if _, ok := shared[k]; ok {
			t.Errorf("caller's map gained %q", k)
		}
	}
}

func TestEmitDoesNotRetainCallersMap(t *testing.T) {
	rec := recording(t)
	data := map[string]any{"step": "before"}
	Info(context.Background(), "test.retain", data)

	// Reusing the map after the call must not change the event already emitted.
	data["step"] = "after"
	data["extra"] = true

	events := rec.Named("test.retain")
	if len(events) != 1 {
		t.Fatalf("recorded %d events, want 1", len(events))
	}
	got, ok := events[0].Data.(map[string]any)
	if !ok {
		t.Fatalf("event data is %T, want map[string]any", events[0].Data)
	}
	if got["step"] != "before" {
		t.Errorf("event step = %v, want before (event aliases the caller's map)", got["step"])
	}
	if _, ok := got["extra"]; ok {
		t.Error("event gained a key added to the caller's map after the call")
	}
	if _, ok := got["source_file"]; !ok {
		t.Error("event lost its source location")
	}
}

func TestOwnDataPassesOtherTypesThrough(t *testing.T) {
	type payload struct{ A int }
	p := payload{A: 1}
	if got := ownData(p); got != p {
		t.Errorf("struct data changed: %v", got)
	}
	if got := ownData(nil); got != nil {
		t.Errorf("nil data became %v", got)
	}
	var nilMap map[string]any
	if got, ok := ownData(nilMap).(map[string]any); !ok || got != nil {
		t.Errorf("typed nil map became %#v", ownData(nilMap))
	}
}
