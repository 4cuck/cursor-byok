package forwarder

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"cursor/gen/agentv1"
	modeladapter "cursor/internal/backend/agent/model"
)

// truncatingProvider cuts its first `truncations` passes off inside a Write call,
// the way a relay does at the output limit, and then answers normally.
type truncatingProvider struct {
	truncations int

	mu       sync.Mutex
	requests []ProviderRequest
}

func (provider *truncatingProvider) StartStream(_ context.Context, request ProviderRequest, sink func(modeladapter.ModelEvent) error) error {
	provider.mu.Lock()
	provider.requests = append(provider.requests, request)
	pass := len(provider.requests)
	provider.mu.Unlock()

	if pass > provider.truncations {
		if err := sink(modeladapter.ModelEvent{Kind: modeladapter.ModelEventKindTextDelta, Text: "Done."}); err != nil {
			return err
		}
		return sink(modeladapter.ModelEvent{Kind: modeladapter.ModelEventKindTurnFinished, FinishReason: "stop"})
	}
	for _, event := range []modeladapter.ModelEvent{
		{Kind: modeladapter.ModelEventKindTextDelta, Text: "Writing the file now."},
		{
			Kind:       modeladapter.ModelEventKindPartialToolCall,
			ToolCallID: "call-write",
			ToolCall: &agentv1.ToolCall{Tool: &agentv1.ToolCall_EditToolCall{
				EditToolCall: &agentv1.EditToolCall{Args: &agentv1.EditArgs{Path: "/srv/app.py"}},
			}},
		},
		{
			Kind:              modeladapter.ModelEventKindTurnFinished,
			FinishReason:      "length",
			TruncatedToolCall: &modeladapter.TruncatedToolCall{CallID: "call-write", ToolName: "Write", Path: "/srv/app.py"},
		},
	} {
		if err := sink(event); err != nil {
			return err
		}
	}
	return nil
}

func (provider *truncatingProvider) snapshot() []ProviderRequest {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	return append([]ProviderRequest(nil), provider.requests...)
}

func startTruncatedToolTurn(t *testing.T, provider *truncatingProvider) (*StreamBroker, *ActiveStream) {
	t.Helper()
	store := NewConversationFileStore(t.TempDir())
	conversation := testConversation([]HistoryEntry{
		testUserMessageEntry(t, 1, "request-truncated-tool", "write the file"),
	})
	persisted, err := store.SaveConversationWithEntries(conversation.ConversationID, conversation, conversation.Entries)
	if err != nil {
		t.Fatalf("SaveConversationWithEntries() error = %v", err)
	}
	broker := NewStreamBroker()
	service := newServiceWithDependencies(store, NewHistoryProjector(), contextProjectionLifecycleCompiler{}, provider, broker)
	stream, err := broker.OpenStream("request-truncated-tool", persisted.ConversationID, 1, "relay-custom-model", "relay-custom-model", agentv1.AgentMode_AGENT_MODE_AGENT, "write the file")
	if err != nil {
		t.Fatalf("OpenStream() error = %v", err)
	}
	stream.CheckpointConversation = cloneConversationFile(persisted)
	if err := service.requestProviderAction(stream, providerActionStart); err != nil {
		t.Fatalf("requestProviderAction(start) error = %v", err)
	}
	return broker, stream
}

func waitForProviderPasses(t *testing.T, provider *truncatingProvider, stream *ActiveStream, want int) []ProviderRequest {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		stream.mu.Lock()
		active := stream.ProviderActive
		stream.mu.Unlock()
		if requests := provider.snapshot(); len(requests) >= want && !active {
			// Leave time for a pass that should not have been started.
			time.Sleep(100 * time.Millisecond)
			return provider.snapshot()
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("provider passes = %d, want %d", len(provider.snapshot()), want)
	return nil
}

func TestTruncatedToolCallResumesTurnWithLargerBudget(t *testing.T) {
	provider := &truncatingProvider{truncations: 2}
	broker, stream := startTruncatedToolTurn(t, provider)
	requests := waitForProviderPasses(t, provider, stream, 3)
	if len(requests) != 3 {
		t.Fatalf("provider passes = %d, want 3", len(requests))
	}

	// The raise has to outlive the pass that follows the first cut-off.
	wantBudgets := []int{providerDefaultMaxOutputTokens, maxOutputTokensRecoveryMinBudget, maxOutputTokensRecoveryMinBudget}
	for index, request := range requests {
		if request.MaxTokens != wantBudgets[index] {
			t.Fatalf("pass %d max_tokens = %d, want %d", index+1, request.MaxTokens, wantBudgets[index])
		}
	}

	told := false
	for _, message := range requests[1].Messages {
		told = told || (message.Role == "user" && strings.Contains(message.Content, "Your last Write call reached the output token limit"))
	}
	if !told {
		t.Fatalf("second pass does not tell the model its call was cut off: %+v", requests[1].Messages)
	}

	stream.mu.Lock()
	status := stream.Status
	stream.mu.Unlock()
	if status == StreamStatusFailed {
		t.Fatal("turn failed, want it to go on after the cut-off call")
	}

	events, err := broker.ReadFromCursor(stream.RequestID, 0)
	if err != nil {
		t.Fatalf("ReadFromCursor() error = %v", err)
	}
	closed := 0
	for _, event := range events {
		completed := event.Message.GetInteractionUpdate().GetToolCallCompleted()
		if completed.GetCallId() == "call-write" && completed.GetToolCall().GetEditToolCall().GetResult().GetError() != nil {
			closed++
		}
	}
	if closed != 2 {
		t.Fatalf("edit cards closed with an error = %d, want 2", closed)
	}
}

func TestTruncatedToolCallGivesUpAfterRepeatedCutOffs(t *testing.T) {
	provider := &truncatingProvider{truncations: 100}
	broker, stream := startTruncatedToolTurn(t, provider)
	want := maxTruncatedToolRecoveries + 1
	if requests := waitForProviderPasses(t, provider, stream, want); len(requests) != want {
		t.Fatalf("provider passes = %d, want %d", len(requests), want)
	}
	events, err := broker.ReadFromCursor(stream.RequestID, 0)
	if err != nil {
		t.Fatalf("ReadFromCursor() error = %v", err)
	}
	if len(events) == 0 {
		t.Fatal("stream events are empty")
	}
	if terminal := events[len(events)-1]; !terminal.End || terminal.TerminalErrorCode != outputTruncatedTerminalCode {
		t.Fatalf("terminal event = %+v, want %s", terminal, outputTruncatedTerminalCode)
	}
}
