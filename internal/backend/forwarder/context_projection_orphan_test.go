// context_projection_orphan_test.go 验证「孤儿工具结果」的历史宽容处理：
// 历史 turn（turnSeq < currentTurnSeq）因中断/溢出收口产生的孤儿工具结果
// 必须摘要化继续（与 incomplete tool chain 同等待遇），而不是让整个会话
// 的所有后续请求永久失败（cannot summarize turn）。
package forwarder

import (
	"fmt"
	"strings"
	"testing"

	modeladapter "cursor/internal/backend/agent/model"
)

func TestIsHistoricalInterruptedToolChainAcceptsOrphanToolResult(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		reason         string
		turnSeq        int64
		currentTurnSeq int64
		want           bool
	}{
		{
			name:           "historical orphan tool result is tolerated",
			reason:         `orphan tool result for call "call-1"`,
			turnSeq:        5,
			currentTurnSeq: 8,
			want:           true,
		},
		{
			name:           "orphan tool result in current turn stays fatal",
			reason:         `orphan tool result for call "call-1"`,
			turnSeq:        8,
			currentTurnSeq: 8,
			want:           false,
		},
		{
			name:           "incomplete tool chain in historical turn stays tolerated",
			reason:         `incomplete tool chain for call "call-1"`,
			turnSeq:        5,
			currentTurnSeq: 8,
			want:           true,
		},
		{
			name:           "duplicate tool call id in historical turn stays fatal",
			reason:         `duplicate tool call id "call-1"`,
			turnSeq:        5,
			currentTurnSeq: 8,
			want:           false,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := isHistoricalInterruptedToolChain(tc.reason, tc.turnSeq, tc.currentTurnSeq)
			if got != tc.want {
				t.Fatalf("isHistoricalInterruptedToolChain(%q, %d, %d) = %t, want %t", tc.reason, tc.turnSeq, tc.currentTurnSeq, got, tc.want)
			}
		})
	}
}

// TestBuildContextProjectionSummaryPlanToleratesHistoricalOrphanToolResult
// 复现线上故障：会话 3c9d78b3 的 turn 5 因溢出失败收口产生孤儿工具结果后，
// 所有后续请求在投影阶段立即失败（cannot summarize turn 5）。修复后该会话
// 应能继续压缩并生成投影计划，而不是永久毒死。
func TestBuildContextProjectionSummaryPlanToleratesHistoricalOrphanToolResult(t *testing.T) {
	entries := make([]HistoryEntry, 0, 16)
	for turn := int64(1); turn <= 8; turn++ {
		requestID := "request-" + fmt.Sprint(turn)
		entries = append(entries, testUserMessageEntry(t, turn, requestID, "question "+fmt.Sprint(turn)))
		if turn == 5 {
			// 无对应 tool_call、无 ToolCall 载荷的孤儿工具结果（失败收口产物）
			entries = append(entries, newToolResultEntry(turn, requestID, "call-orphan-5", "Read", `{"path":"x"}`, "orphan result", "", nil))
			continue
		}
		entries = append(entries, newAssistantTextEntry(turn, requestID, "answer "+fmt.Sprint(turn), "", ""))
	}
	conversation := testConversation(entries)
	conversation.CurrentTurnSeq = 8
	conversation.CurrentRequestID = "request-8"

	plan, err := buildContextProjectionSummaryPlan(conversation, "model-a", nil, 150_000, 160_000, 10_000)
	if err != nil {
		t.Fatalf("buildContextProjectionSummaryPlan() error = %v (historical orphan tool result must not poison the conversation)", err)
	}
	if plan == nil {
		t.Fatal("buildContextProjectionSummaryPlan() = nil, want projection plan")
	}
	if len(plan.CompactedTurns) == 0 {
		t.Fatal("projection plan compacted no turns")
	}
}

func TestNormalizeReplayMessageSequenceDropsOrphanToolResults(t *testing.T) {
	t.Parallel()

	input := []modeladapter.Message{
		{Role: "tool", ToolCallID: "0_tool_orphan_leading", Name: "Edit", Content: `{"success":{}}`},
		{Role: "user", Content: "root request"},
		{Role: "tool", ToolCallID: "0_tool_orphan_mid", Name: "Read", Content: "dangling result"},
		{
			Role: "assistant",
			ToolCalls: []modeladapter.ToolCallDescriptor{{
				ID:       "1_tool_valid",
				Type:     "function",
				Function: modeladapter.ToolCallFunctionShape{Name: "Read", Arguments: `{"path":"a.go"}`},
			}},
		},
		{Role: "tool", ToolCallID: "1_tool_valid", Name: "Read", Content: "valid result"},
		{Role: "tool", ToolCallID: "1_tool_mismatched", Name: "Read", Content: "wrong id"},
		{Role: "assistant", Content: "done"},
	}

	got := normalizeReplayMessageSequence(input)
	if err := validateDelegatedMessageStructure(got); err != nil {
		t.Fatalf("normalizeReplayMessageSequence() produced structurally invalid sequence: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("len(got) = %d, want 4 (user, assistant tool_call, valid tool result, assistant text): %#v", len(got), got)
	}
	if got[0].Role != "user" || got[1].Role != "assistant" || got[2].Role != "tool" || got[2].ToolCallID != "1_tool_valid" || got[3].Role != "assistant" {
		t.Fatalf("unexpected normalized sequence: %#v", got)
	}
}

// TestBuildContextProjectionSummaryPlanToleratesOrphanToolInImportedPrehistory
// reproduces an existing context.json whose turn_seq=0 imported prehistory starts
// with an orphan role="tool" entry (left behind by an older import). Compaction
// must normalize and summarize the prehistory instead of failing every turn.
func TestBuildContextProjectionSummaryPlanToleratesOrphanToolInImportedPrehistory(t *testing.T) {
	conversation := testConversation(nil)
	importedEntries := []HistoryEntry{
		testModelMessageEntry(t, 0, "", modeladapter.Message{
			Role:       "tool",
			ToolCallID: "0_tool_e540853a-26f2-4db2-b374-a00be9083",
			Name:       "Edit",
			Content:    `{"success":{"linesAdded":31}}`,
		}),
		testModelMessageEntry(t, 0, "", modeladapter.Message{Role: "user", Content: "imported root question"}),
		testModelMessageEntry(t, 0, "", modeladapter.Message{
			Role: "assistant",
			ToolCalls: []modeladapter.ToolCallDescriptor{{
				ID:       "1_tool_valid",
				Type:     "function",
				Function: modeladapter.ToolCallFunctionShape{Name: "Read", Arguments: `{"path":"main.go"}`},
			}},
		}),
		testModelMessageEntry(t, 0, "", modeladapter.Message{
			Role:       "tool",
			ToolCallID: "1_tool_valid",
			Name:       "Read",
			Content:    "valid imported read result",
		}),
		testModelMessageEntry(t, 0, "", modeladapter.Message{Role: "assistant", Content: "imported answer"}),
	}
	entries := append([]HistoryEntry(nil), importedEntries...)
	for turn := int64(1); turn <= 6; turn++ {
		requestID := fmt.Sprintf("request-%d", turn)
		entries = append(entries,
			testUserMessageEntry(t, turn, requestID, fmt.Sprintf("question %d", turn)),
			newAssistantTextEntry(turn, requestID, fmt.Sprintf("answer %d", turn), "", ""),
		)
	}
	appendEntriesInPlace(conversation, entries)
	conversation.CurrentTurnSeq = 6
	conversation.CurrentRequestID = "request-6"

	plan, err := buildContextProjectionSummaryPlan(conversation, "model-a", nil, 150_000, 160_000, 10_000)
	if err != nil {
		t.Fatalf("buildContextProjectionSummaryPlan() error = %v (imported orphan tool result must not poison the conversation)", err)
	}
	if plan == nil {
		t.Fatal("buildContextProjectionSummaryPlan() = nil, want projection plan")
	}
	if plan.ProjectionSummaryStartEntrySeq != conversation.Entries[0].Seq {
		t.Fatalf("summary start seq = %d, want %d", plan.ProjectionSummaryStartEntrySeq, conversation.Entries[0].Seq)
	}
	messages, err := NewService(t.TempDir(), nilResolver{}).buildCompactionSummaryMessages(newPendingCompaction(plan))
	if err != nil {
		t.Fatalf("buildCompactionSummaryMessages() error = %v", err)
	}
	text := contextProjectionMessageText(messages)
	if !strings.Contains(text, "imported root question") || !strings.Contains(text, "valid imported read result") {
		t.Fatalf("summary missed valid imported prehistory entries: %s", text)
	}
}
