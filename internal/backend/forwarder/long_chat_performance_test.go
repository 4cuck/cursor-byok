package forwarder

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"cursor/gen/agentv1"
	"cursor/internal/appdata"
	modeladapter "cursor/internal/backend/agent/model"
	legacyruntime "cursor/internal/runtime"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type stubPerfConfigProvider struct {
	inc           bool
	persistDeb    time.Duration
	ckptInterval  time.Duration
	ckptRecent    int
	cursorFast    bool
	thresholdPct  int
	maxTokens     int
	recentFull    int
	staleMaxKB    int
}

func (s stubPerfConfigProvider) LongChatPerformanceSettings() (bool, time.Duration, time.Duration, int, bool, int, int, int, int) {
	return s.inc, s.persistDeb, s.ckptInterval, s.ckptRecent, s.cursorFast, s.thresholdPct, s.maxTokens, s.recentFull, s.staleMaxKB
}

func TestIncrementalWALAppendsWithoutRewritingContextJSONAndLoadsLosslessly(t *testing.T) {
	historyRoot := t.TempDir()
	store := NewConversationFileStore(historyRoot)
	convID := "aaaaaaaa-1111-2222-3333-444444444444"

	base := &ConversationFile{
		ConversationID:     convID,
		RootConversationID: convID,
		Mode:               "agent",
		NextTurnSeq:        1,
		NextEntrySeq:       1,
	}
	persisted, err := store.SaveConversationWithEntries(convID, base, []HistoryEntry{
		testUserMessageEntry(t, 1, "req-1", "turn 1 prompt"),
		newAssistantTextEntry(1, "req-1", "turn 1 reply", "", ""),
	})
	if err != nil {
		t.Fatalf("SaveConversationWithEntries(turn 1) error = %v", err)
	}
	ctxPath := store.contextPath(convID)
	beforeStat, err := os.Stat(ctxPath)
	if err != nil {
		t.Fatalf("stat context.json: %v", err)
	}
	time.Sleep(25 * time.Millisecond)

	// Append turn 2 via AppendEntriesWithMeta: context.json must NOT be rewritten;
	// new entries go to context.delta.jsonl and state.json updates atomically.
	persisted.TokenDetailsUsedTokens = 7777
	meta, assigned, err := store.AppendEntriesWithMeta(convID, persisted, []HistoryEntry{
		testUserMessageEntry(t, 2, "req-2", "turn 2 prompt"),
		newAssistantTextEntry(2, "req-2", "turn 2 reply", "", ""),
	})
	if err != nil {
		t.Fatalf("AppendEntriesWithMeta() error = %v", err)
	}
	if len(assigned) != 2 || assigned[0].Seq != 3 || assigned[1].Seq != 4 {
		t.Fatalf("assigned seqs = %+v, want seq 3..4", assigned)
	}
	if meta.TokenDetailsUsedTokens != 7777 {
		t.Fatalf("meta TokenDetailsUsedTokens = %d, want 7777", meta.TokenDetailsUsedTokens)
	}

	afterStat, err := os.Stat(ctxPath)
	if err != nil {
		t.Fatalf("stat context.json after delta: %v", err)
	}
	if !afterStat.ModTime().Equal(beforeStat.ModTime()) || afterStat.Size() != beforeStat.Size() {
		t.Fatalf("context.json was rewritten during incremental WAL append")
	}
	if _, err := os.Stat(store.contextDeltaPath(convID)); err != nil {
		t.Fatalf("expected context.delta.jsonl to exist: %v", err)
	}

	// UpdateConversationMeta must also leave both context.json and context.delta.jsonl untouched.
	deltaBefore, err := os.Stat(store.contextDeltaPath(convID))
	if err != nil {
		t.Fatalf("stat delta: %v", err)
	}
	time.Sleep(25 * time.Millisecond)
	if _, err := store.UpdateConversationMeta(convID, func(c *ConversationFile) error {
		c.TokenDetailsUsedTokens = 8888
		return nil
	}); err != nil {
		t.Fatalf("UpdateConversationMeta() error = %v", err)
	}
	deltaAfter, _ := os.Stat(store.contextDeltaPath(convID))
	if !deltaAfter.ModTime().Equal(deltaBefore.ModTime()) {
		t.Fatalf("UpdateConversationMeta modified context.delta.jsonl")
	}

	// Fresh store (cold cache) merges context.json + context.delta.jsonl losslessly.
	coldStore := NewConversationFileStore(historyRoot)
	loaded, err := coldStore.LoadConversation(convID)
	if err != nil {
		t.Fatalf("LoadConversation() error = %v", err)
	}
	if len(loaded.Entries) != 4 {
		t.Fatalf("loaded entries = %d, want 4", len(loaded.Entries))
	}
	if loaded.TokenDetailsUsedTokens != 8888 {
		t.Fatalf("loaded TokenDetailsUsedTokens = %d, want 8888", loaded.TokenDetailsUsedTokens)
	}

	// ReplaceEntries removes context.delta.jsonl cleanly.
	replaced, err := store.ReplaceEntries(convID, []HistoryEntry{
		testUserMessageEntry(t, 1, "req-replaced", "fresh compacted history"),
	}, nil)
	if err != nil {
		t.Fatalf("ReplaceEntries() error = %v", err)
	}
	if len(replaced.Entries) != 1 {
		t.Fatalf("replaced entries = %d, want 1", len(replaced.Entries))
	}
	if _, err := os.Stat(store.contextDeltaPath(convID)); !os.IsNotExist(err) {
		t.Fatalf("context.delta.jsonl should be removed after ReplaceEntries")
	}
}

func TestProjectorCachesHistoricalTurnsAndBoundsLiveCheckpointProjection(t *testing.T) {
	projector := NewHistoryProjector()
	conv := buildSyntheticLongConversation(t, "conv-long-cache", 30, 2)

	// Full replay twice: second call hits per-turn cache and must return identical output.
	first, err := projector.ProjectPromptReplay(conv)
	if err != nil {
		t.Fatalf("first ProjectPromptReplay() error = %v", err)
	}
	second, err := projector.ProjectPromptReplay(conv)
	if err != nil {
		t.Fatalf("second ProjectPromptReplay() error = %v", err)
	}
	if len(first) != len(second) || len(first) == 0 {
		t.Fatalf("cached replay length mismatch: %d vs %d", len(first), len(second))
	}
	firstJSON, _ := json.Marshal(first)
	secondJSON, _ := json.Marshal(second)
	if !bytes.Equal(firstJSON, secondJSON) {
		t.Fatal("cached ProjectPromptReplay output differed from uncached output")
	}

	// Single-pass ProjectPromptReplayWithStableCount matches separate prefix projection.
	withStable, stableCount, err := projector.ProjectPromptReplayWithStableCount(conv, conv.CurrentTurnSeq)
	if err != nil {
		t.Fatalf("ProjectPromptReplayWithStableCount() error = %v", err)
	}
	prefixConv := cloneConversationFile(conv)
	prefixConv.Entries = stableReplayEntriesBeforeTurn(conv.Entries, conv.CurrentTurnSeq)
	prefixMsgs, err := NewHistoryProjector().ProjectPromptReplay(prefixConv)
	if err != nil {
		t.Fatalf("prefix ProjectPromptReplay() error = %v", err)
	}
	if stableCount != len(prefixMsgs) {
		t.Fatalf("stableCount = %d, want %d", stableCount, len(prefixMsgs))
	}
	if len(withStable) != len(first) {
		t.Fatalf("withStable len = %d, want %d", len(withStable), len(first))
	}

	// Bounded live checkpoint keeps only newest 6 turns in state.Turns / Blobs while canonical conv is untouched.
	bounded, err := projector.ProjectCheckpointProjectionWithOptions(conv, checkpointProjectionOptions{
		MaxRootMessagesBytes: maxCheckpointWireBytes,
		RecentBlobTurns:      6,
	})
	if err != nil {
		t.Fatalf("ProjectCheckpointProjectionWithOptions() error = %v", err)
	}
	if got := len(bounded.State.GetTurns()); got != 6 {
		t.Fatalf("bounded checkpoint turns = %d, want 6", got)
	}
	if len(conv.Entries) == 0 {
		t.Fatal("canonical conversation entries were unexpectedly modified")
	}
}

func TestTrimCheckpointForWireLinearMatchesSizeLimit(t *testing.T) {
	state := &agentv1.ConversationStateStructure{
		Mode: agentv1.AgentMode_AGENT_MODE_AGENT.Enum(),
	}
	for i := 0; i < 400; i++ {
		state.RootPromptMessagesJson = append(state.RootPromptMessagesJson, []byte(fmt.Sprintf(`{"role":"user","content":"%s-%d"}`, strings.Repeat("a", 4096), i)))
	}
	trimCheckpointForWire(state, maxCheckpointWireBytes)
	if got := proto.Size(state); got > maxCheckpointWireBytes {
		t.Fatalf("trimmed proto.Size = %d, want <= %d", got, maxCheckpointWireBytes)
	}
	if len(state.RootPromptMessagesJson) == 0 {
		t.Fatal("expected newest root messages to survive trim")
	}
	last := string(state.RootPromptMessagesJson[len(state.RootPromptMessagesJson)-1])
	if !strings.Contains(last, "-399") {
		t.Fatalf("last kept root message = %q, want newest message -399", last[:min(80, len(last))])
	}
}

func TestConfigurableCompactionBudgetsAndStaleToolLimit(t *testing.T) {
	service := &Service{
		perfConfig: stubPerfConfigProvider{
			inc:          true,
			persistDeb:   500 * time.Millisecond,
			ckptInterval: 1500 * time.Millisecond,
			ckptRecent:   12,
			cursorFast:   true,
			thresholdPct: 70,
			maxTokens:    250_000,
			recentFull:   8,
			staleMaxKB:   -1,
		},
	}
	// For a 1,000,000 token window (like Gemini Hydrogen), maxTokens=250,000 caps both standard and Cursor budgets.
	if got := service.configuredAutoCompactionBudgetTokens(1_000_000, 10_000); got != 250_000 {
		t.Fatalf("configuredAutoCompactionBudgetTokens(1M) = %d, want 250000", got)
	}
	if got := service.configuredCursorCompactionBudgetTokens(1_000_000); got != 250_000 {
		t.Fatalf("configuredCursorCompactionBudgetTokens(1M) = %d, want 250000", got)
	}
	// For a 200,000 token window, 70% = 140,000 (< 250,000) wins.
	if got := service.configuredAutoCompactionBudgetTokens(200_000, 10_000); got != 140_000 {
		t.Fatalf("configuredAutoCompactionBudgetTokens(200K) = %d, want 140000", got)
	}
	// Disabling aggressive stale tool truncation (-1) preserves a 12 KB historical Read result verbatim.
	bigRead := strings.Repeat("line of code\n", 1000) // ~13 KB (> 8 KB stale threshold, < 64 KB Read limit)
	gotDisabled := limitProjectedToolResultReplayWithStaleLimit("Read", bigRead, "", false, true, service.configuredStaleToolResultReplayLimit())
	if len(gotDisabled) < 10*1024 {
		t.Fatalf("stale truncation disabled shortened output to %d bytes", len(gotDisabled))
	}
	gotDefault := limitProjectedToolResultReplayWithStaleLimit("Read", bigRead, "", false, true, staleToolResultReplayLimit)
	if len(gotDefault) > staleToolResultReplayLimit {
		t.Fatalf("default stale truncation exceeded %d bytes: got %d", staleToolResultReplayLimit, len(gotDefault))
	}
}

type cursorFastPathTestResolver struct{}

func (cursorFastPathTestResolver) SelectChannelForModel(_ context.Context, modelID string) (*legacyruntime.ResolvedChannel, error) {
	return &legacyruntime.ResolvedChannel{
		ID:                  modelID,
		Source:              legacyruntime.ModelSourceCursorAccount,
		Model:               "gemini-4-hydrogen",
		ContextWindowTokens: 1_000_000,
	}, nil
}
func (cursorFastPathTestResolver) ProviderStreamIdleTimeout(context.Context) time.Duration       { return time.Minute }
func (cursorFastPathTestResolver) TurnStaleTimeout(context.Context) time.Duration                { return time.Minute }
func (cursorFastPathTestResolver) NativeDelegationProgressTimeout(context.Context) time.Duration { return time.Minute }

type countingCompiler struct {
	inner              PromptCompiler
	compileEntryCounts []int
	deriveCalls        int
}

func (c *countingCompiler) Compile(conversation *ConversationFile, mode agentv1.AgentMode, latestUserText string, modelName string, customSystemPrompt string) (CompiledConversation, error) {
	count := 0
	if conversation != nil {
		count = len(conversation.Entries)
	}
	c.compileEntryCounts = append(c.compileEntryCounts, count)
	return c.inner.Compile(conversation, mode, latestUserText, modelName, customSystemPrompt)
}

func (c *countingCompiler) DerivePromptContexts(conversation *ConversationFile, mode agentv1.AgentMode, latestUserText string) ([]PromptContextMessage, error) {
	c.deriveCalls++
	return c.inner.DerivePromptContexts(conversation, mode, latestUserText)
}

type captureProviderGateway struct {
	lastReq ProviderRequest
	doneCh  chan struct{}
}

func (g *captureProviderGateway) StartStream(_ context.Context, req ProviderRequest, sink func(modeladapter.ModelEvent) error) error {
	g.lastReq = req
	if g.doneCh != nil {
		close(g.doneCh)
	}
	return sink(modeladapter.ModelEvent{
		Kind:         modeladapter.ModelEventKindTurnFinished,
		FinishReason: "stop",
	})
}

func TestCursorAccountFastPathCompilesOnlyCurrentTurnWithLazyFullFallback(t *testing.T) {
	store := NewConversationFileStore(t.TempDir())
	conv := buildSyntheticLongConversation(t, "conv-cursor-fastpath", 25, 2)
	persisted, err := store.SaveConversationWithEntries(conv.ConversationID, conv, conv.Entries)
	if err != nil {
		t.Fatalf("SaveConversationWithEntries() error = %v", err)
	}

	// Seed a saved upstream Cursor checkpoint so HasCursorAccountState is true.
	modeladapter.ClearCursorAccountStateAndSnapshots(conv.ConversationID)
	t.Cleanup(func() { modeladapter.ClearCursorAccountStateAndSnapshots(conv.ConversationID) })
	seedState := &agentv1.ConversationStateStructure{
		Mode:         agentv1.AgentMode_AGENT_MODE_AGENT.Enum(),
		Turns:        [][]byte{bytes.Repeat([]byte{0xab}, 32)},
		TokenDetails: &agentv1.ConversationTokenDetails{UsedTokens: 50_000, MaxTokens: 1_000_000},
	}
	rawState, _ := proto.Marshal(seedState)
	statePath := fmt.Sprintf("%s/%s/cursor-agent-state.bin", appdata.HistoryRootPath(), conv.ConversationID)
	if err := os.MkdirAll(appdata.HistoryRootPath()+"/"+conv.ConversationID, 0o755); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}
	if err := os.WriteFile(statePath, rawState, 0o600); err != nil {
		t.Fatalf("write cursor-agent-state.bin: %v", err)
	}
	if !modeladapter.HasCursorAccountState(conv.ConversationID) {
		t.Fatal("expected seeded Cursor account state to be detected")
	}

	projector := NewHistoryProjector()
	counter := &countingCompiler{
		inner: NewPromptCompiler(projector, NewToolCatalog(), NewReminderInjector(), nil, nil),
	}
	provider := &captureProviderGateway{doneCh: make(chan struct{})}
	broker := NewStreamBroker()
	service := newServiceWithDependencies(store, projector, counter, provider, broker)
	service.resolver = cursorFastPathTestResolver{}

	stream, err := broker.OpenStream(persisted.CurrentRequestID, persisted.ConversationID, persisted.CurrentTurnSeq, "cursor_account:gemini-4-hydrogen", "gemini-4-hydrogen", agentv1.AgentMode_AGENT_MODE_AGENT, "question 25")
	if err != nil {
		t.Fatalf("OpenStream() error = %v", err)
	}
	if err := service.replaceCheckpointConversation(stream, persisted); err != nil {
		t.Fatalf("replaceCheckpointConversation() error = %v", err)
	}
	if err := service.driveProvider(stream); err != nil {
		t.Fatalf("driveProvider() error = %v", err)
	}
	select {
	case <-provider.doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for provider call")
	}

	if counter.deriveCalls != 0 {
		t.Fatalf("DerivePromptContexts calls = %d, want 0 on Cursor fast path", counter.deriveCalls)
	}
	if len(counter.compileEntryCounts) != 1 || counter.compileEntryCounts[0] >= len(persisted.Entries) {
		t.Fatalf("fast-path Compile entry counts = %v (full=%d), want single compile of current turn only", counter.compileEntryCounts, len(persisted.Entries))
	}
	if provider.lastReq.CursorFallbackMessages == nil {
		t.Fatal("expected CursorFallbackMessages closure to be attached")
	}
	fallbackMsgs, err := provider.lastReq.CursorFallbackMessages()
	if err != nil {
		t.Fatalf("CursorFallbackMessages() error = %v", err)
	}
	if len(fallbackMsgs) <= len(provider.lastReq.Messages) {
		t.Fatalf("fallback messages = %d, want full history > fast-path %d", len(fallbackMsgs), len(provider.lastReq.Messages))
	}
}

func buildSyntheticLongConversation(tb testing.TB, convID string, turns int, toolCallsPerTurn int) *ConversationFile {
	tb.Helper()
	conv := &ConversationFile{
		ConversationID:        convID,
		RootConversationID:    convID,
		Mode:                  "agent",
		NextTurnSeq:           1,
		NextEntrySeq:          1,
		TokenDetailsMaxTokens: 1_000_000,
	}
	shellPayload := strings.Repeat("output line 0123456789abcdef\n", 180) // ~5 KB per tool result
	entries := make([]HistoryEntry, 0, turns*(2+toolCallsPerTurn*2))
	for turn := 1; turn <= turns; turn++ {
		reqID := fmt.Sprintf("req-%d", turn)
		userPayload, err := protojson.Marshal(&agentv1.UserMessage{
			Text:      fmt.Sprintf("question %d", turn),
			MessageId: fmt.Sprintf("msg-%d", turn),
			Mode:      agentv1.AgentMode_AGENT_MODE_AGENT,
		})
		if err != nil {
			tb.Fatalf("marshal user message: %v", err)
		}
		entries = append(entries, HistoryEntry{
			TurnSeq:   int64(turn),
			RequestID: reqID,
			Role:      "user",
			Kind:      "user_message",
			Payload:   userPayload,
		})
		for tc := 0; tc < toolCallsPerTurn; tc++ {
			callID := fmt.Sprintf("call-%d-%d", turn, tc)
			args := fmt.Sprintf(`{"command":"echo turn %d step %d"}`, turn, tc)
			entries = append(entries, newToolResultEntry(int64(turn), reqID, callID, "Shell", args, shellPayload, "", nil))
		}
		entries = append(entries, newAssistantTextEntry(int64(turn), reqID, fmt.Sprintf("answer for turn %d", turn), "", ""))
	}
	appendEntriesInPlace(conv, entries)
	conv.CurrentTurnSeq = int64(turns)
	conv.CurrentRequestID = fmt.Sprintf("req-%d", turns)
	return conv
}

// BenchmarkLongChatHotPaths measures the optimized hot paths on a 200-turn (~20 MB) conversation.
func BenchmarkLongChatHotPaths(b *testing.B) {
	conv := buildSyntheticLongConversation(b, "conv-bench-long", 200, 10)
	historyRoot := b.TempDir()
	store := NewConversationFileStore(historyRoot)
	persisted, err := store.SaveConversationWithEntries(conv.ConversationID, conv, conv.Entries)
	if err != nil {
		b.Fatalf("seed long conversation: %v", err)
	}
	projector := NewHistoryProjector()
	// Warm per-turn caches once (simulating turn 201+ in an active long chat).
	if _, err := projector.ProjectPromptReplay(persisted); err != nil {
		b.Fatalf("warm replay: %v", err)
	}
	if _, err := projector.ProjectCheckpointProjectionWithOptions(persisted, checkpointProjectionOptions{
		MaxRootMessagesBytes: maxCheckpointWireBytes,
		RecentBlobTurns:      12,
	}); err != nil {
		b.Fatalf("warm checkpoint: %v", err)
	}

	b.Run("AppendEntriesWithMeta_WAL", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, _, err := store.AppendEntriesWithMeta(persisted.ConversationID, persisted, []HistoryEntry{
				newAssistantTextEntry(201, "req-201", "incremental delta reply", "", ""),
			})
			if err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("UpdateConversationMeta", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := store.UpdateConversationMeta(persisted.ConversationID, func(c *ConversationFile) error {
				c.TokenDetailsUsedTokens = uint32(100000 + i)
				return nil
			}); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("ProjectCheckpoint_BoundedWarm", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := projector.ProjectCheckpointProjectionWithOptions(persisted, checkpointProjectionOptions{
				MaxRootMessagesBytes: maxCheckpointWireBytes,
				RecentBlobTurns:      12,
			}); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("ProjectPromptReplay_WarmCache", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, _, err := projector.ProjectPromptReplayWithStableCount(persisted, persisted.CurrentTurnSeq); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("ProjectStructuredState_FastPrecheck", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := projectConversationStructuredState(persisted); err != nil {
				b.Fatal(err)
			}
		}
	})
}
