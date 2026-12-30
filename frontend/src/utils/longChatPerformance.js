import { asBoolean } from "./valueCast.js";

export const DEFAULT_LONG_CHAT_PERFORMANCE = {
  incrementalHistoryPersist: true,
  historyPersistDebounceMs: 500,
  checkpointMinIntervalMs: 1500,
  checkpointRecentTurns: 12,
  cursorFastPathEnabled: true,
  cursorBlobMemoryCacheMB: 128,
  asyncCursorBlobDiskWrite: true,
  autoCompactionThresholdPercent: 90,
  autoCompactionMaxTokens: 0,
  recentFullTurnsPreserved: 5,
  staleToolResultMaxKB: 4,
  autoPruneOrphanBlobs: true,
  orphanBlobRetentionDays: 7,
};

function clampIntOrDefault(value, fallback, min, max) {
  const parsed = Number(value);
  if (!Number.isFinite(parsed) || parsed <= 0) {
    return fallback;
  }
  const rounded = Math.round(parsed);
  if (rounded < min) return min;
  if (rounded > max) return max;
  return rounded;
}

function clampAllowUnlimited(value, fallback, min, max) {
  const parsed = Number(value);
  if (!Number.isFinite(parsed) || parsed === 0) {
    return fallback;
  }
  if (parsed < 0) {
    return -1;
  }
  const rounded = Math.round(parsed);
  if (rounded < min) return min;
  if (rounded > max) return max;
  return rounded;
}

export function normalizeLongChatPerformance(source) {
  const raw = source && typeof source === "object" ? source : {};
  const maxTokensRaw = Number(raw.autoCompactionMaxTokens);
  let autoCompactionMaxTokens = 0;
  if (Number.isFinite(maxTokensRaw) && maxTokensRaw > 0) {
    autoCompactionMaxTokens = Math.min(2_000_000, Math.max(32_000, Math.round(maxTokensRaw)));
  }
  return {
    incrementalHistoryPersist: asBoolean(raw.incrementalHistoryPersist, DEFAULT_LONG_CHAT_PERFORMANCE.incrementalHistoryPersist),
    historyPersistDebounceMs: clampIntOrDefault(raw.historyPersistDebounceMs, DEFAULT_LONG_CHAT_PERFORMANCE.historyPersistDebounceMs, 100, 10_000),
    checkpointMinIntervalMs: clampIntOrDefault(raw.checkpointMinIntervalMs, DEFAULT_LONG_CHAT_PERFORMANCE.checkpointMinIntervalMs, 250, 15_000),
    checkpointRecentTurns: clampAllowUnlimited(raw.checkpointRecentTurns, DEFAULT_LONG_CHAT_PERFORMANCE.checkpointRecentTurns, 1, 500),
    cursorFastPathEnabled: asBoolean(raw.cursorFastPathEnabled, DEFAULT_LONG_CHAT_PERFORMANCE.cursorFastPathEnabled),
    cursorBlobMemoryCacheMB: clampIntOrDefault(raw.cursorBlobMemoryCacheMB, DEFAULT_LONG_CHAT_PERFORMANCE.cursorBlobMemoryCacheMB, 16, 2048),
    asyncCursorBlobDiskWrite: asBoolean(raw.asyncCursorBlobDiskWrite, DEFAULT_LONG_CHAT_PERFORMANCE.asyncCursorBlobDiskWrite),
    autoCompactionThresholdPercent: clampIntOrDefault(raw.autoCompactionThresholdPercent, DEFAULT_LONG_CHAT_PERFORMANCE.autoCompactionThresholdPercent, 30, 95),
    autoCompactionMaxTokens,
    recentFullTurnsPreserved: clampIntOrDefault(raw.recentFullTurnsPreserved, DEFAULT_LONG_CHAT_PERFORMANCE.recentFullTurnsPreserved, 1, 30),
    staleToolResultMaxKB: clampAllowUnlimited(raw.staleToolResultMaxKB, DEFAULT_LONG_CHAT_PERFORMANCE.staleToolResultMaxKB, 1, 128),
    autoPruneOrphanBlobs: asBoolean(raw.autoPruneOrphanBlobs, DEFAULT_LONG_CHAT_PERFORMANCE.autoPruneOrphanBlobs),
    orphanBlobRetentionDays: clampIntOrDefault(raw.orphanBlobRetentionDays, DEFAULT_LONG_CHAT_PERFORMANCE.orphanBlobRetentionDays, 1, 365),
  };
}
