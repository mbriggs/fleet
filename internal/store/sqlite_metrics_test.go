package store

import (
	"context"
	"testing"

	"github.com/mbriggs/fleet/internal/fleet"
)

// One measurement recorded often must not push the others off the list.
func TestListLatestMetricsKeepsEveryName(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := OpenInMemoryDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	add := func(name string, value float64) {
		t.Helper()
		if _, err := db.RecordMetric(ctx, "gs", nil, name, value, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	add("rare", 1)
	for i := range 20 {
		add("often", float64(i))
	}
	got, err := db.ListLatestMetrics(ctx, nil, nil, 5, 3)
	if err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	newest := 0.0
	for _, m := range got {
		count[m.Name]++
		if m.Name == "often" {
			newest = max(newest, m.Value)
		}
	}
	if count["rare"] != 1 || count["often"] != 3 || newest != 19 {
		t.Fatalf("got %v with newest %v, want 1 rare and the latest 3 of the other", count, newest)
	}
	if all, err := db.ListMetrics(ctx, (*fleet.AgentID)(nil), nil, 100); err != nil || len(all) != 21 {
		t.Fatalf("got %d, %v, want all 21", len(all), err)
	}
}
