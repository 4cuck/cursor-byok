import assert from "node:assert/strict";
import test from "node:test";

import {
  DEFAULT_LONG_CHAT_PERFORMANCE,
  normalizeLongChatPerformance,
} from "./longChatPerformance.js";

test("normalizeLongChatPerformance applies automatic lossless defaults for missing input", () => {
  const normalized = normalizeLongChatPerformance(undefined);
  assert.deepEqual(normalized, DEFAULT_LONG_CHAT_PERFORMANCE);
});

test("normalizeLongChatPerformance clamps bounds and preserves -1 unlimited sentinels", () => {
  const normalized = normalizeLongChatPerformance({
    incrementalHistoryPersist: false,
    historyPersistDebounceMs: 25,
    checkpointMinIntervalMs: 99_999,
    checkpointRecentTurns: -9,
    cursorFastPathEnabled: false,
    cursorBlobMemoryCacheMB: 2,
    asyncCursorBlobDiskWrite: false,
    autoCompactionThresholdPercent: 15,
    autoCompactionMaxTokens: 250_000,
    recentFullTurnsPreserved: 100,
    staleToolResultMaxKB: -3,
    autoPruneOrphanBlobs: false,
    orphanBlobRetentionDays: 500,
  });
  assert.deepEqual(normalized, {
    incrementalHistoryPersist: false,
    historyPersistDebounceMs: 100,
    checkpointMinIntervalMs: 15_000,
    checkpointRecentTurns: -1,
    cursorFastPathEnabled: false,
    cursorBlobMemoryCacheMB: 16,
    asyncCursorBlobDiskWrite: false,
    autoCompactionThresholdPercent: 30,
    autoCompactionMaxTokens: 250_000,
    recentFullTurnsPreserved: 30,
    staleToolResultMaxKB: -1,
    autoPruneOrphanBlobs: false,
    orphanBlobRetentionDays: 365,
  });
});
