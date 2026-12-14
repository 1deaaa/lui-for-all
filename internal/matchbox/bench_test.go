package matchbox_test

import (
	"testing"
	"time"

	"lui-for-all/backend/internal/matchbox"
)

func benchmarkManager(b *testing.B) *matchbox.Manager {
	b.Helper()
	mgr, err := matchbox.New(matchbox.Options{
		Store: matchbox.NewInMemoryStore(nil), MasterKey: "bench-master-key",
		Now: func() time.Time { return time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		b.Fatal(err)
	}
	if err := mgr.InitializeDefaults(); err != nil {
		b.Fatal(err)
	}
	return mgr
}

func BenchmarkPlatformsProjection(b *testing.B) {
	mgr := benchmarkManager(b)
	for b.Loop() {
		_ = mgr.Platforms(false, true)
	}
}

func BenchmarkQuotaStatus(b *testing.B) {
	mgr := benchmarkManager(b)
	for b.Loop() {
		_ = mgr.QuotaStatusFor("-1")
	}
}

func BenchmarkParseConfigYAML(b *testing.B) {
	raw := matchbox.DefaultSeedYAML()
	for b.Loop() {
		if _, err := matchbox.ParseConfigYAML(raw); err != nil {
			b.Fatal(err)
		}
	}
}
