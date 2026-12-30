<script setup>
import SettingsRow from "@/components/settings/SettingsRow.vue";
import SettingsSection from "@/components/settings/SettingsSection.vue";
import Button from "@/components/ui/Button.vue";
import Input from "@/components/ui/Input.vue";
import Switch from "@/components/ui/Switch.vue";
import { useMessage } from "@/composables/useMessage";
import { showModal } from "@/composables/useModal";
import { getCursorBlobCacheStats, pruneCursorBlobCache } from "@/services/clientApi";
import { appState, saveLongChatPerformanceSettings, toUserError } from "@/state/appState";
import { DEFAULT_LONG_CHAT_PERFORMANCE, normalizeLongChatPerformance } from "@/utils/configNormalize";
import { computed, onMounted, reactive, ref, watch } from "vue";

const props = defineProps({
  autosave: {
    type: Object,
    required: true,
  },
});

const message = useMessage();
const showAdvancedEngine = ref(false);

const PRESETS = {
  balanced: {
    label: "完整上下文（默认）",
    values: { ...DEFAULT_LONG_CHAT_PERFORMANCE },
  },
  fast: {
    label: "极速长会话（250K 自动摘要）",
    values: {
      incrementalHistoryPersist: true,
      historyPersistDebounceMs: 1000,
      checkpointMinIntervalMs: 3000,
      checkpointRecentTurns: 8,
      cursorFastPathEnabled: true,
      cursorBlobMemoryCacheMB: 256,
      asyncCursorBlobDiskWrite: true,
      autoCompactionThresholdPercent: 70,
      autoCompactionMaxTokens: 250_000,
      recentFullTurnsPreserved: 8,
      staleToolResultMaxKB: 4,
      autoPruneOrphanBlobs: true,
      orphanBlobRetentionDays: 7,
    },
  },
  verbatim: {
    label: "最大原样保留",
    values: {
      incrementalHistoryPersist: true,
      historyPersistDebounceMs: 500,
      checkpointMinIntervalMs: 1500,
      checkpointRecentTurns: -1,
      cursorFastPathEnabled: true,
      cursorBlobMemoryCacheMB: 256,
      asyncCursorBlobDiskWrite: true,
      autoCompactionThresholdPercent: 95,
      autoCompactionMaxTokens: 0,
      recentFullTurnsPreserved: 10,
      staleToolResultMaxKB: -1,
      autoPruneOrphanBlobs: true,
      orphanBlobRetentionDays: 7,
    },
  },
};

const draft = reactive({
  incrementalHistoryPersist: true,
  historyPersistDebounceMs: "500",
  checkpointMinIntervalMs: "1500",
  checkpointRecentTurns: "12",
  cursorFastPathEnabled: true,
  cursorBlobMemoryCacheMB: "128",
  asyncCursorBlobDiskWrite: true,
  autoCompactionThresholdPercent: "90",
  autoCompactionMaxTokens: "0",
  recentFullTurnsPreserved: "5",
  staleToolResultMaxKB: "4",
  autoPruneOrphanBlobs: true,
  orphanBlobRetentionDays: "7",
});

const fieldStates = reactive({
  preset: { busy: false, error: "", retry: null },
  incrementalHistoryPersist: { busy: false, error: "", retry: null },
  cursorFastPathEnabled: { busy: false, error: "", retry: null },
  asyncCursorBlobDiskWrite: { busy: false, error: "", retry: null },
  autoPruneOrphanBlobs: { busy: false, error: "", retry: null },
  historyPersistDebounceMs: { busy: false, queued: false, error: "" },
  checkpointMinIntervalMs: { busy: false, queued: false, error: "" },
  checkpointRecentTurns: { busy: false, queued: false, error: "" },
  cursorBlobMemoryCacheMB: { busy: false, queued: false, error: "" },
  autoCompactionThresholdPercent: { busy: false, queued: false, error: "" },
  autoCompactionMaxTokens: { busy: false, queued: false, error: "" },
  recentFullTurnsPreserved: { busy: false, queued: false, error: "" },
  staleToolResultMaxKB: { busy: false, queued: false, error: "" },
  orphanBlobRetentionDays: { busy: false, queued: false, error: "" },
});

const blobStats = reactive({
  loading: false,
  pruning: false,
  error: "",
  loaded: false,
  fileCount: 0,
  totalBytes: 0,
  memoryEntries: 0,
  memoryBytes: 0,
});

function syncDraftFromStore(value) {
  const perf = normalizeLongChatPerformance(value);
  for (const key of ["incrementalHistoryPersist", "cursorFastPathEnabled", "asyncCursorBlobDiskWrite", "autoPruneOrphanBlobs"]) {
    if (!fieldStates[key].busy) {
      draft[key] = perf[key];
    }
  }
  const numericFields = [
    "historyPersistDebounceMs",
    "checkpointMinIntervalMs",
    "checkpointRecentTurns",
    "cursorBlobMemoryCacheMB",
    "autoCompactionThresholdPercent",
    "autoCompactionMaxTokens",
    "recentFullTurnsPreserved",
    "staleToolResultMaxKB",
    "orphanBlobRetentionDays",
  ];
  for (const key of numericFields) {
    if (!fieldStates[key].busy && !fieldStates[key].queued) {
      draft[key] = String(perf[key]);
    }
  }
}

watch(
  () => appState.longChatPerformance,
  (value) => {
    syncDraftFromStore(value);
  },
  { immediate: true, deep: true },
);

const activePresetKey = computed(() => {
  const current = normalizeLongChatPerformance(appState.longChatPerformance);
  for (const [key, preset] of Object.entries(PRESETS)) {
    const matches = Object.entries(preset.values).every(([field, val]) => current[field] === val);
    if (matches) return key;
  }
  return "custom";
});

function formatBytes(bytes) {
  const value = Number(bytes || 0);
  if (!Number.isFinite(value) || value <= 0) return "0 B";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let unitIndex = 0;
  let scaled = value;
  while (scaled >= 1024 && unitIndex < units.length - 1) {
    scaled /= 1024;
    unitIndex += 1;
  }
  return `${scaled.toFixed(unitIndex === 0 ? 0 : 1)} ${units[unitIndex]}`;
}

const blobStatsDescription = computed(() => {
  if (blobStats.loading && !blobStats.loaded) {
    return "正在统计本地 Cursor KV Blob 缓存占用…";
  }
  if (!blobStats.loaded) {
    return "统计 history/cursor-agent-blobs 目录中的文件数量与空间占用。";
  }
  return `磁盘共 ${blobStats.fileCount.toLocaleString()} 个文件（${formatBytes(blobStats.totalBytes)}），内存 LRU 缓存 ${blobStats.memoryEntries.toLocaleString()} 项（${formatBytes(blobStats.memoryBytes)}）。所有仍被任意已保存会话引用的 Blob 均受严格保护，不会丢失上下文。`;
});

const isBusy = (key) => Boolean(fieldStates[key]?.busy || fieldStates[key]?.queued || appState.configSaving);
const autosaveKey = (field) => `performance.${field}`;

async function handleToggle(field, enabled) {
  const state = fieldStates[field];
  const nextValue = Boolean(enabled);
  const previous = draft[field];
  draft[field] = nextValue;
  state.error = "";
  state.retry = () => handleToggle(field, nextValue);
  state.busy = true;
  try {
    await props.autosave.run(autosaveKey(field), async () => {
      const result = await saveLongChatPerformanceSettings({ [field]: nextValue });
      if (!result?.ok) {
        throw new Error(result?.error || "保存失败");
      }
    });
  } catch (error) {
    draft[field] = previous;
    state.error = toUserError(error);
  } finally {
    state.busy = false;
  }
}

function handleNumericInput(field, rawValue) {
  const state = fieldStates[field];
  draft[field] = String(rawValue ?? "");
  state.error = "";
  state.queued = true;
  props.autosave.schedule(
    autosaveKey(field),
    async () => {
      state.queued = false;
      state.busy = true;
      try {
        const parsed = Number(draft[field]);
        if (!Number.isFinite(parsed)) {
          throw new Error("请输入有效数字");
        }
        const result = await saveLongChatPerformanceSettings({ [field]: Math.round(parsed) });
        if (!result?.ok) {
          throw new Error(result?.error || "保存失败");
        }
      } catch (error) {
        state.error = toUserError(error);
        throw error;
      } finally {
        state.busy = false;
      }
    },
    { debounceMs: 500 },
  );
}

async function flushNumericField(field) {
  const state = fieldStates[field];
  try {
    await props.autosave.flush(autosaveKey(field));
  } catch {
    // surfaced on field row
  } finally {
    state.queued = false;
  }
}

async function retryNumericField(field) {
  const state = fieldStates[field];
  state.queued = false;
  state.error = "";
  try {
    await props.autosave.retry(autosaveKey(field));
  } catch {
    // surfaced on field row
  }
}

async function applyPreset(presetKey) {
  const preset = PRESETS[presetKey];
  if (!preset) return;
  fieldStates.preset.error = "";
  fieldStates.preset.retry = () => applyPreset(presetKey);
  fieldStates.preset.busy = true;
  try {
    await props.autosave.run("performance.preset", async () => {
      const result = await saveLongChatPerformanceSettings(preset.values);
      if (!result?.ok) {
        throw new Error(result?.error || "应用预设失败");
      }
    });
    syncDraftFromStore(appState.longChatPerformance);
    message.success(`已应用「${preset.label}」`);
  } catch (error) {
    fieldStates.preset.error = toUserError(error);
  } finally {
    fieldStates.preset.busy = false;
  }
}

async function refreshBlobStats() {
  blobStats.loading = true;
  blobStats.error = "";
  try {
    const result = await getCursorBlobCacheStats();
    blobStats.fileCount = Number(result?.fileCount || 0);
    blobStats.totalBytes = Number(result?.totalBytes || 0);
    blobStats.memoryEntries = Number(result?.memoryEntries || 0);
    blobStats.memoryBytes = Number(result?.memoryBytes || 0);
    blobStats.loaded = true;
  } catch (error) {
    blobStats.error = toUserError(error);
  } finally {
    blobStats.loading = false;
  }
}

async function handlePruneBlobs(allUnreferenced = false) {
  const days = allUnreferenced ? 0 : Math.max(1, Math.round(Number(draft.orphanBlobRetentionDays) || 7));
  const confirmed = await showModal({
    title: allUnreferenced ? "清理全部孤儿 Blob" : `清理 ${days} 天前孤儿 Blob`,
    content: allUnreferenced
      ? "将扫描全部已保存会话的 Checkpoint，仅删除未被任何会话引用的孤儿 Cursor KV Blob 文件，不会影响现有会话上下文。确定继续吗？"
      : `将扫描全部已保存会话的 Checkpoint，仅删除未被任何会话引用且早于 ${days} 天的 Cursor KV Blob 文件，不会影响现有会话上下文。确定继续吗？`,
    confirmText: "开始安全清理",
    cancelText: "取消",
  });
  if (!confirmed) return;

  blobStats.pruning = true;
  blobStats.error = "";
  try {
    const result = await pruneCursorBlobCache(days);
    blobStats.fileCount = Number(result?.remainingFiles || 0);
    blobStats.totalBytes = Number(result?.remainingBytes || 0);
    blobStats.loaded = true;
    const deleted = Number(result?.deletedFiles || 0);
    const freed = formatBytes(result?.freedBytes || 0);
    const protectedCount = Number(result?.protectedFiles || 0);
    message.success(`已清理 ${deleted.toLocaleString()} 个孤儿文件，释放 ${freed}（已保护 ${protectedCount.toLocaleString()} 个活跃引用）`);
  } catch (error) {
    blobStats.error = toUserError(error);
  } finally {
    blobStats.pruning = false;
  }
}

onMounted(() => {
  void refreshBlobStats();
});
</script>

<template>
  <div class="space-y-8">
    <SettingsSection title="长会话加速与上下文策略">
      <SettingsRow
        label="运行模式预设"
        description="所有本地防卡顿优化（增量 WAL 落盘、Checkpoint 增量缓存、Cursor 账户快速路径、分片异步 Blob 与孤儿自动清理）均默认自动开启，无需手动配置。此处可按需选择大窗口模型的上下文摘要策略（热加载立即生效）。"
        :busy="fieldStates.preset.busy || appState.configSaving"
        :error="fieldStates.preset.error"
        @retry="fieldStates.preset.retry?.()"
      >
        <div class="flex flex-wrap items-center gap-2">
          <Button
            v-for="(preset, key) in PRESETS"
            :key="key"
            :variant="activePresetKey === key ? 'primary' : 'default'"
            :disabled="fieldStates.preset.busy || appState.configSaving"
            @click="applyPreset(key)"
          >
            {{ preset.label }}
          </Button>
        </div>
      </SettingsRow>

      <SettingsRow
        label="活跃上下文 Token 上限（可选）"
        description="填 0 表示仅按模型窗口比例触发（完整保留原始长上下文）。若希望 1M 大窗口模型（如 Gemini Hydrogen）在超长会话下仍保持接近新会话的首字速度，可设为 200000–300000，超出后自动摘要旧轮次并保留近期完整上下文。"
        :busy="isBusy('autoCompactionMaxTokens')"
        :error="fieldStates.autoCompactionMaxTokens.error"
        @retry="retryNumericField('autoCompactionMaxTokens')"
      >
        <div class="w-[220px] max-w-full">
          <Input
            :model-value="draft.autoCompactionMaxTokens"
            type="number"
            min="0"
            max="2000000"
            step="10000"
            placeholder="0 = 跟随窗口比例"
            @update:model-value="(v) => handleNumericInput('autoCompactionMaxTokens', v)"
            @blur="flushNumericField('autoCompactionMaxTokens')"
            @keydown.enter.prevent="flushNumericField('autoCompactionMaxTokens')"
          />
        </div>
      </SettingsRow>

      <SettingsRow
        label="自动摘要触发比例（%）"
        description="上下文用量达到模型窗口该比例时触发自动摘要/非破坏性投影（30–95%，默认 90%）。"
        :busy="isBusy('autoCompactionThresholdPercent')"
        :error="fieldStates.autoCompactionThresholdPercent.error"
        @retry="retryNumericField('autoCompactionThresholdPercent')"
      >
        <div class="w-[220px] max-w-full">
          <Input
            :model-value="draft.autoCompactionThresholdPercent"
            type="number"
            min="30"
            max="95"
            placeholder="默认 90"
            @update:model-value="(v) => handleNumericInput('autoCompactionThresholdPercent', v)"
            @blur="flushNumericField('autoCompactionThresholdPercent')"
            @keydown.enter.prevent="flushNumericField('autoCompactionThresholdPercent')"
          />
        </div>
      </SettingsRow>

      <SettingsRow
        label="摘要时完整保留近期轮数"
        description="自动投影摘要旧轮次时，原样保留不压缩的最近对话轮数（1–30，默认 5）。"
        :busy="isBusy('recentFullTurnsPreserved')"
        :error="fieldStates.recentFullTurnsPreserved.error"
        @retry="retryNumericField('recentFullTurnsPreserved')"
      >
        <div class="w-[220px] max-w-full">
          <Input
            :model-value="draft.recentFullTurnsPreserved"
            type="number"
            min="1"
            max="30"
            placeholder="默认 5"
            @update:model-value="(v) => handleNumericInput('recentFullTurnsPreserved', v)"
            @blur="flushNumericField('recentFullTurnsPreserved')"
            @keydown.enter.prevent="flushNumericField('recentFullTurnsPreserved')"
          />
        </div>
      </SettingsRow>
    </SettingsSection>

    <SettingsSection title="Cursor Blob 存储维护">
      <SettingsRow
        label="启动时自动清理孤儿 Blob"
        description="应用启动后在后台低优先级清理超出保留天数的未引用 Cursor KV Blob（所有已保存会话引用的 Blob 均受严格保护），防止磁盘目录过度膨胀。"
        :busy="isBusy('autoPruneOrphanBlobs')"
        :error="fieldStates.autoPruneOrphanBlobs.error"
        @retry="fieldStates.autoPruneOrphanBlobs.retry?.()"
      >
        <Switch
          compact
          label=""
          :enabled="draft.autoPruneOrphanBlobs"
          :busy="isBusy('autoPruneOrphanBlobs')"
          :disabled="isBusy('autoPruneOrphanBlobs')"
          aria-label="启动时自动清理孤儿 Blob"
          @change="(v) => handleToggle('autoPruneOrphanBlobs', v)"
        />
      </SettingsRow>

      <SettingsRow
        label="未引用 Blob 保留天数"
        description="自动或手动清理旧孤儿 Blob 时保留最近多少天内的未引用文件（1–365 天，默认 7 天）。"
        :busy="isBusy('orphanBlobRetentionDays')"
        :error="fieldStates.orphanBlobRetentionDays.error"
        @retry="retryNumericField('orphanBlobRetentionDays')"
      >
        <div class="w-[220px] max-w-full">
          <Input
            :model-value="draft.orphanBlobRetentionDays"
            type="number"
            min="1"
            max="365"
            placeholder="默认 7"
            @update:model-value="(v) => handleNumericInput('orphanBlobRetentionDays', v)"
            @blur="flushNumericField('orphanBlobRetentionDays')"
            @keydown.enter.prevent="flushNumericField('orphanBlobRetentionDays')"
          />
        </div>
      </SettingsRow>

      <SettingsRow
        label="本地 Blob 存储占用"
        :description="blobStatsDescription"
        :busy="blobStats.loading || blobStats.pruning"
        :error="blobStats.error"
        @retry="refreshBlobStats"
      >
        <div class="flex flex-wrap items-center gap-2">
          <Button
            variant="default"
            :disabled="blobStats.loading || blobStats.pruning"
            @click="refreshBlobStats"
          >
            <span
              class="icon-[mdi--refresh] text-[15px]"
              aria-hidden="true"
            />刷新
          </Button>
          <Button
            variant="default"
            :disabled="blobStats.loading || blobStats.pruning"
            @click="handlePruneBlobs(false)"
          >
            <span
              class="icon-[mdi--broom] text-[15px]"
              aria-hidden="true"
            />清理旧孤儿
          </Button>
          <Button
            variant="default"
            :disabled="blobStats.loading || blobStats.pruning"
            @click="handlePruneBlobs(true)"
          >
            <span
              class="icon-[mdi--delete-sweep-outline] text-[15px]"
              aria-hidden="true"
            />清理全部孤儿
          </Button>
        </div>
      </SettingsRow>
    </SettingsSection>

    <SettingsSection title="高级本地引擎参数（一般无需修改）">
      <SettingsRow
        label="展开底层引擎微调项"
        description="所有本地加速项均已使用最优自适应默认值；仅在排查问题或自定义极端工作负载时展开调整。"
      >
        <Button
          variant="default"
          @click="showAdvancedEngine = !showAdvancedEngine"
        >
          {{ showAdvancedEngine ? "收起高级参数" : "展开高级参数" }}
        </Button>
      </SettingsRow>

      <template v-if="showAdvancedEngine">
        <SettingsRow
          label="增量追加落盘（WAL）"
          description="将新消息与工具结果以追加日志（context.delta.jsonl）写入磁盘，避免每次落盘重写完整 context.json。读取时自动合并，完整保留全部历史。"
          :busy="isBusy('incrementalHistoryPersist')"
          :error="fieldStates.incrementalHistoryPersist.error"
          @retry="fieldStates.incrementalHistoryPersist.retry?.()"
        >
          <Switch
            compact
            label=""
            :enabled="draft.incrementalHistoryPersist"
            :busy="isBusy('incrementalHistoryPersist')"
            :disabled="isBusy('incrementalHistoryPersist')"
            aria-label="增量追加落盘（WAL）"
            @change="(v) => handleToggle('incrementalHistoryPersist', v)"
          />
        </SettingsRow>

        <SettingsRow
          label="Cursor 账户快速路径"
          description="当 Cursor 账户模型已有云端 Checkpoint 时跳过本地冗余全量 Prompt 重编译；若上游拒绝 Checkpoint 会自动回退全量历史恢复。"
          :busy="isBusy('cursorFastPathEnabled')"
          :error="fieldStates.cursorFastPathEnabled.error"
          @retry="fieldStates.cursorFastPathEnabled.retry?.()"
        >
          <Switch
            compact
            label=""
            :enabled="draft.cursorFastPathEnabled"
            :busy="isBusy('cursorFastPathEnabled')"
            :disabled="isBusy('cursorFastPathEnabled')"
            aria-label="Cursor 账户快速路径"
            @change="(v) => handleToggle('cursorFastPathEnabled', v)"
          />
        </SettingsRow>

        <SettingsRow
          label="异步分片写入 Cursor Blob"
          description="在后台队列分片写入 Cursor KV Blob 与上游 Checkpoint，避免同步磁盘 I/O 阻塞流式读取。"
          :busy="isBusy('asyncCursorBlobDiskWrite')"
          :error="fieldStates.asyncCursorBlobDiskWrite.error"
          @retry="fieldStates.asyncCursorBlobDiskWrite.retry?.()"
        >
          <Switch
            compact
            label=""
            :enabled="draft.asyncCursorBlobDiskWrite"
            :busy="isBusy('asyncCursorBlobDiskWrite')"
            :disabled="isBusy('asyncCursorBlobDiskWrite')"
            aria-label="异步分片写入 Cursor Blob"
            @change="(v) => handleToggle('asyncCursorBlobDiskWrite', v)"
          />
        </SettingsRow>

        <SettingsRow
          label="历史落盘防抖（毫秒）"
          description="回合内多次工具结果合并写入磁盘的等待间隔（100–10000 ms，默认 500）。"
          :busy="isBusy('historyPersistDebounceMs')"
          :error="fieldStates.historyPersistDebounceMs.error"
          @retry="retryNumericField('historyPersistDebounceMs')"
        >
          <div class="w-[220px] max-w-full">
            <Input
              :model-value="draft.historyPersistDebounceMs"
              type="number"
              min="100"
              max="10000"
              placeholder="默认 500"
              @update:model-value="(v) => handleNumericInput('historyPersistDebounceMs', v)"
              @blur="flushNumericField('historyPersistDebounceMs')"
              @keydown.enter.prevent="flushNumericField('historyPersistDebounceMs')"
            />
          </div>
        </SettingsRow>

        <SettingsRow
          label="Checkpoint 最小推送间隔（毫秒）"
          description="回合进行中向 Cursor IDE 推送非强制 Checkpoint 的最小间隔（250–15000 ms，默认 1500；长会话超过 500 条时自动放宽至 3000）。"
          :busy="isBusy('checkpointMinIntervalMs')"
          :error="fieldStates.checkpointMinIntervalMs.error"
          @retry="retryNumericField('checkpointMinIntervalMs')"
        >
          <div class="w-[220px] max-w-full">
            <Input
              :model-value="draft.checkpointMinIntervalMs"
              type="number"
              min="250"
              max="15000"
              placeholder="默认 1500"
              @update:model-value="(v) => handleNumericInput('checkpointMinIntervalMs', v)"
              @blur="flushNumericField('checkpointMinIntervalMs')"
              @keydown.enter.prevent="flushNumericField('checkpointMinIntervalMs')"
            />
          </div>
        </SettingsRow>

        <SettingsRow
          label="在线 Checkpoint 同步轮数"
          description="实时推送 Checkpoint 时仅同步最近 N 轮的 KV Blob（默认 12，填 -1 表示同步全部历史轮次）。完整历史始终保存在本地。"
          :busy="isBusy('checkpointRecentTurns')"
          :error="fieldStates.checkpointRecentTurns.error"
          @retry="retryNumericField('checkpointRecentTurns')"
        >
          <div class="w-[220px] max-w-full">
            <Input
              :model-value="draft.checkpointRecentTurns"
              type="number"
              min="-1"
              max="500"
              placeholder="默认 12（-1 = 全部）"
              @update:model-value="(v) => handleNumericInput('checkpointRecentTurns', v)"
              @blur="flushNumericField('checkpointRecentTurns')"
              @keydown.enter.prevent="flushNumericField('checkpointRecentTurns')"
            />
          </div>
        </SettingsRow>

        <SettingsRow
          label="Cursor Blob 内存缓存上限（MB）"
          description="进程内热 Blob LRU 缓存上限（16–2048 MB，默认 128）。淘汰项仍保留在磁盘，需要时自动回源。"
          :busy="isBusy('cursorBlobMemoryCacheMB')"
          :error="fieldStates.cursorBlobMemoryCacheMB.error"
          @retry="retryNumericField('cursorBlobMemoryCacheMB')"
        >
          <div class="w-[220px] max-w-full">
            <Input
              :model-value="draft.cursorBlobMemoryCacheMB"
              type="number"
              min="16"
              max="2048"
              placeholder="默认 128"
              @update:model-value="(v) => handleNumericInput('cursorBlobMemoryCacheMB', v)"
              @blur="flushNumericField('cursorBlobMemoryCacheMB')"
              @keydown.enter.prevent="flushNumericField('cursorBlobMemoryCacheMB')"
            />
          </div>
        </SettingsRow>

        <SettingsRow
          label="历史工具结果回放上限（KB）"
          description="第三方模型回放历史轮次超大工具输出时的截断上限（1–128 KB，默认 4 KB；填 -1 禁用激进陈旧截断以最大化 Prompt Cache 稳定）。"
          :busy="isBusy('staleToolResultMaxKB')"
          :error="fieldStates.staleToolResultMaxKB.error"
          @retry="retryNumericField('staleToolResultMaxKB')"
        >
          <div class="w-[220px] max-w-full">
            <Input
              :model-value="draft.staleToolResultMaxKB"
              type="number"
              min="-1"
              max="128"
              placeholder="默认 4（-1 = 不激进截断）"
              @update:model-value="(v) => handleNumericInput('staleToolResultMaxKB', v)"
              @blur="flushNumericField('staleToolResultMaxKB')"
              @keydown.enter.prevent="flushNumericField('staleToolResultMaxKB')"
            />
          </div>
        </SettingsRow>
      </template>
    </SettingsSection>
  </div>
</template>
