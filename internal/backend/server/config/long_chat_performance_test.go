package config

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestLongChatPerformanceDefaultsAndLegacyBackfill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	legacy := []byte("backendListenAddr: 127.0.0.1:18090\nproxyListenAddr: 127.0.0.1:18080\n")
	if err := os.WriteFile(path, legacy, 0o600); err != nil {
		t.Fatalf("write legacy config: %v", err)
	}
	got, err := NewStore(path, "").Load(context.Background())
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	perf := got.LongChatPerformance
	if !perf.IncrementalHistoryPersist || !perf.CursorFastPathEnabled || !perf.AsyncCursorBlobDiskWrite || !perf.AutoPruneOrphanBlobs {
		t.Fatalf("legacy config should inherit true performance defaults: %+v", perf)
	}
	if perf.HistoryPersistDebounceMs != DefaultLongChatHistoryPersistDebounceMs ||
		perf.CheckpointMinIntervalMs != DefaultLongChatCheckpointMinIntervalMs ||
		perf.CheckpointRecentTurns != DefaultLongChatCheckpointRecentTurns ||
		perf.CursorBlobMemoryCacheMB != DefaultLongChatCursorBlobMemoryCacheMB ||
		perf.AutoCompactionThresholdPercent != DefaultLongChatAutoCompactionThresholdPercent ||
		perf.AutoCompactionMaxTokens != 0 ||
		perf.RecentFullTurnsPreserved != DefaultLongChatRecentFullTurnsPreserved ||
		perf.StaleToolResultMaxKB != DefaultLongChatStaleToolResultMaxKB ||
		perf.OrphanBlobRetentionDays != DefaultLongChatOrphanBlobRetentionDays {
		t.Fatalf("unexpected default longChatPerformance: %+v", perf)
	}
}

func TestNormalizeLongChatPerformanceBoundsAndExplicitDisable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	store := NewStore(path, "")
	cfg := DefaultConfig()
	cfg.LongChatPerformance = LongChatPerformanceConfig{
		IncrementalHistoryPersist:      false,
		HistoryPersistDebounceMs:       50,         // clamped to 100
		CheckpointMinIntervalMs:        99_999,     // clamped to 15000
		CheckpointRecentTurns:          -5,         // normalized to -1 (all turns)
		CursorFastPathEnabled:          false,
		CursorBlobMemoryCacheMB:        4,          // clamped to 16
		AsyncCursorBlobDiskWrite:       false,
		AutoCompactionThresholdPercent: 10,         // clamped to 30
		AutoCompactionMaxTokens:        250_000,    // kept
		RecentFullTurnsPreserved:       99,         // clamped to 30
		StaleToolResultMaxKB:           -2,         // normalized to -1 (disabled)
		AutoPruneOrphanBlobs:           false,
		OrphanBlobRetentionDays:        999,        // clamped to 365
	}
	saved, err := store.Save(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	loaded, err := store.Load(context.Background())
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	for _, item := range []LongChatPerformanceConfig{saved.LongChatPerformance, loaded.LongChatPerformance} {
		if item.IncrementalHistoryPersist || item.CursorFastPathEnabled || item.AsyncCursorBlobDiskWrite || item.AutoPruneOrphanBlobs {
			t.Fatalf("explicit false booleans were overwritten: %+v", item)
		}
		if item.HistoryPersistDebounceMs != MinLongChatHistoryPersistDebounceMs {
			t.Fatalf("HistoryPersistDebounceMs = %d, want %d", item.HistoryPersistDebounceMs, MinLongChatHistoryPersistDebounceMs)
		}
		if item.CheckpointMinIntervalMs != MaxLongChatCheckpointMinIntervalMs {
			t.Fatalf("CheckpointMinIntervalMs = %d, want %d", item.CheckpointMinIntervalMs, MaxLongChatCheckpointMinIntervalMs)
		}
		if item.CheckpointRecentTurns != -1 {
			t.Fatalf("CheckpointRecentTurns = %d, want -1", item.CheckpointRecentTurns)
		}
		if item.CursorBlobMemoryCacheMB != MinLongChatCursorBlobMemoryCacheMB {
			t.Fatalf("CursorBlobMemoryCacheMB = %d, want %d", item.CursorBlobMemoryCacheMB, MinLongChatCursorBlobMemoryCacheMB)
		}
		if item.AutoCompactionThresholdPercent != MinLongChatAutoCompactionThresholdPercent {
			t.Fatalf("AutoCompactionThresholdPercent = %d, want %d", item.AutoCompactionThresholdPercent, MinLongChatAutoCompactionThresholdPercent)
		}
		if item.AutoCompactionMaxTokens != 250_000 {
			t.Fatalf("AutoCompactionMaxTokens = %d, want 250000", item.AutoCompactionMaxTokens)
		}
		if item.RecentFullTurnsPreserved != MaxLongChatRecentFullTurnsPreserved {
			t.Fatalf("RecentFullTurnsPreserved = %d, want %d", item.RecentFullTurnsPreserved, MaxLongChatRecentFullTurnsPreserved)
		}
		if item.StaleToolResultMaxKB != -1 {
			t.Fatalf("StaleToolResultMaxKB = %d, want -1", item.StaleToolResultMaxKB)
		}
		if item.OrphanBlobRetentionDays != MaxLongChatOrphanBlobRetentionDays {
			t.Fatalf("OrphanBlobRetentionDays = %d, want %d", item.OrphanBlobRetentionDays, MaxLongChatOrphanBlobRetentionDays)
		}
	}
}
