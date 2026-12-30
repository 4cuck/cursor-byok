package forwarder

import "time"

// longChatPerformanceConfigProvider exposes hot-reloaded long-chat performance
// settings from *serverconfig.Manager without introducing a package cycle.
type longChatPerformanceConfigProvider interface {
	LongChatPerformanceSettings() (
		incrementalHistoryPersist bool,
		historyPersistDebounce time.Duration,
		checkpointMinInterval time.Duration,
		checkpointRecentTurns int,
		cursorFastPathEnabled bool,
		autoCompactionThresholdPercent int,
		autoCompactionMaxTokens int,
		recentFullTurnsPreserved int,
		staleToolResultMaxKB int,
	)
}

type cursorBlobAutoPruneConfigProvider interface {
	CursorBlobAutoPruneSettings() (enabled bool, retentionDays int)
}

type longChatPerformanceSettings struct {
	IncrementalHistoryPersist      bool
	HistoryPersistDebounce         time.Duration
	CheckpointMinInterval          time.Duration
	CheckpointRecentTurns          int // >0 = cap live checkpoint blob sync to newest N turns; <0 = sync all turns
	CursorFastPathEnabled          bool
	AutoCompactionThresholdPercent int // 30..95, default 90
	AutoCompactionMaxTokens        int // 0 = follow percentage of model context window
	RecentFullTurnsPreserved       int // 1..30, default 5
	StaleToolResultMaxKB           int // >0 = KB limit; <0 = disable aggressive stale truncation
}

func defaultLongChatPerformanceSettings() longChatPerformanceSettings {
	return longChatPerformanceSettings{
		IncrementalHistoryPersist:      true,
		HistoryPersistDebounce:         checkpointPersistDebounce,
		CheckpointMinInterval:          checkpointMinSendInterval,
		CheckpointRecentTurns:          12,
		CursorFastPathEnabled:          true,
		AutoCompactionThresholdPercent: 90,
		AutoCompactionMaxTokens:        0,
		RecentFullTurnsPreserved:       contextProjectionRecentTailTurns,
		StaleToolResultMaxKB:           staleToolResultReplayLimit / projectedReplayKiB,
	}
}

func (service *Service) longChatPerformance() longChatPerformanceSettings {
	defaults := defaultLongChatPerformanceSettings()
	if service == nil || service.perfConfig == nil {
		return defaults
	}
	inc, persistDebounce, ckptInterval, recentTurns, cursorFastPath, thresholdPct, maxTokens, recentFullTurns, staleKB := service.perfConfig.LongChatPerformanceSettings()
	if persistDebounce <= 0 {
		persistDebounce = defaults.HistoryPersistDebounce
	}
	if ckptInterval <= 0 {
		ckptInterval = defaults.CheckpointMinInterval
	}
	if recentTurns == 0 {
		recentTurns = defaults.CheckpointRecentTurns
	}
	if thresholdPct <= 0 {
		thresholdPct = defaults.AutoCompactionThresholdPercent
	}
	if maxTokens < 0 {
		maxTokens = 0
	}
	if recentFullTurns <= 0 {
		recentFullTurns = defaults.RecentFullTurnsPreserved
	}
	if staleKB == 0 {
		staleKB = defaults.StaleToolResultMaxKB
	}
	return longChatPerformanceSettings{
		IncrementalHistoryPersist:      inc,
		HistoryPersistDebounce:         persistDebounce,
		CheckpointMinInterval:          ckptInterval,
		CheckpointRecentTurns:          recentTurns,
		CursorFastPathEnabled:          cursorFastPath,
		AutoCompactionThresholdPercent: thresholdPct,
		AutoCompactionMaxTokens:        maxTokens,
		RecentFullTurnsPreserved:       recentFullTurns,
		StaleToolResultMaxKB:           staleKB,
	}
}

func (service *Service) configuredCheckpointMinSendInterval() time.Duration {
	return service.longChatPerformance().CheckpointMinInterval
}

func (service *Service) configuredCheckpointPersistDebounce() time.Duration {
	return service.longChatPerformance().HistoryPersistDebounce
}

func (service *Service) configuredStaleToolResultReplayLimit() int {
	kb := service.longChatPerformance().StaleToolResultMaxKB
	if kb < 0 {
		return -1
	}
	if kb == 0 {
		return staleToolResultReplayLimit
	}
	return kb * projectedReplayKiB
}

func (service *Service) configuredAutoCompactionBudgetTokens(contextWindowSize, reserveTokens int64) int64 {
	if contextWindowSize <= 0 {
		return 0
	}
	if reserveTokens <= 0 {
		reserveTokens = compactionAutoReserveTokens
	}
	cfg := service.longChatPerformance()
	ratio := float64(cfg.AutoCompactionThresholdPercent) / 100.0
	if ratio <= 0 || ratio > 0.99 {
		ratio = compactionAutoWindowRatio
	}
	byPercent := int64(float64(contextWindowSize) * ratio)
	byReserve := contextWindowSize - reserveTokens
	budget := byPercent
	if byReserve < budget {
		budget = byReserve
	}
	if cfg.AutoCompactionMaxTokens > 0 && int64(cfg.AutoCompactionMaxTokens) < budget {
		budget = int64(cfg.AutoCompactionMaxTokens)
	}
	if budget < 1 {
		return 1
	}
	return budget
}

// configuredCursorCompactionBudgetTokens returns the active token budget for
// Cursor Account models. Under default settings (90% threshold, no absolute cap),
// it preserves Cursor IDE's 95% blocking fallback so Cursor's cloud server gets
// first chance to summarize. When the user explicitly sets a tighter cap or lower
// threshold in the admin panel, that configured ceiling takes effect.
func (service *Service) configuredCursorCompactionBudgetTokens(contextWindowSize int64) int64 {
	defaultBlocking := cursorBlockingCompactionBudgetTokens(contextWindowSize)
	if contextWindowSize <= 0 || service == nil || service.perfConfig == nil {
		return defaultBlocking
	}
	cfg := service.longChatPerformance()
	budget := defaultBlocking
	if cfg.AutoCompactionThresholdPercent > 0 && cfg.AutoCompactionThresholdPercent < 90 {
		byPercent := int64(float64(contextWindowSize) * (float64(cfg.AutoCompactionThresholdPercent) / 100.0))
		if byPercent > 0 && byPercent < budget {
			budget = byPercent
		}
	}
	if cfg.AutoCompactionMaxTokens > 0 && int64(cfg.AutoCompactionMaxTokens) < budget {
		budget = int64(cfg.AutoCompactionMaxTokens)
	}
	if budget < 1 {
		return 1
	}
	return budget
}
