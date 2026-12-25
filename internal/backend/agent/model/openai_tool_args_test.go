package modeladapter

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"testing/iotest"
)

func TestOpenAIChatRelayTermination(t *testing.T) {
	const tool = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"Read","arguments":"{}"}}]}}]}` + "\n\n"
	const text = `data: {"choices":[{"delta":{"content":"ok"}}]}` + "\n\n"
	const finish = `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n"
	const stop = `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n"
	const done = "data: [DONE]\n\n"
	const usage = `data: {"choices":[],"usage":{"completion_tokens":7}}` + "\n\n"
	readErr := errors.New("relay read failed")
	for _, tt := range []struct {
		name, stream     string
		tailErr, wantErr error
		wantTools        int
		wantFinish       string
		wantTokens       int64
	}{
		{name: "read error", stream: tool, tailErr: readErr, wantErr: readErr},
		{name: "read timeout", stream: tool, tailErr: os.ErrDeadlineExceeded, wantErr: os.ErrDeadlineExceeded},
		{name: "blank finish before timeout", stream: tool + strings.Replace(stop, `"stop"`, `" "`, 1), tailErr: os.ErrDeadlineExceeded, wantErr: os.ErrDeadlineExceeded},
		{name: "unconfirmed tool EOF", stream: tool, wantErr: io.ErrUnexpectedEOF},
		{name: "usage alone does not confirm tool", stream: tool + usage, wantErr: io.ErrUnexpectedEOF},
		{name: "earlier finish cannot confirm later tool", stream: stop + tool, wantErr: io.ErrUnexpectedEOF},
		{name: "finish before read failure", stream: tool + finish, tailErr: readErr, wantErr: readErr, wantTools: 1},
		{name: "finish then usage", stream: tool + finish + usage + done, wantTools: 1, wantFinish: "tool_calls", wantTokens: 7},
		{name: "relay stop promotes tool", stream: tool + stop, wantTools: 1, wantFinish: "tool_calls"},
		{name: "done alone confirms tool", stream: tool + done, wantTools: 1},
		{name: "text only EOF", stream: text, wantFinish: "stop"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var body io.Reader = strings.NewReader(tt.stream)
			if tt.tailErr != nil {
				body = io.MultiReader(body, iotest.ErrReader(tt.tailErr))
			}
			adapter := &OpenAIAdapter{client: relayStreamTestClient(body)}
			tools, finishes := 0, 0
			err := adapter.streamChatCompletions(context.Background(), StreamRequest{
				OpenAIEndpoint: "/v1/chat/completions", ModelCallID: "call-test",
				Tools: []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"Read","parameters":{"type":"object","properties":{}}}}`)},
			}, "https://relay.invalid", "test", "gpt-test", 0, false, func(event ModelEvent) error {
				switch event.Kind {
				case ModelEventKindToolLikeCompleted:
					tools++
					if call := event.ToolInvocation; call == nil || call.ToolName != "Read" || string(call.ArgsJSON) != "{}" {
						t.Errorf("unexpected tool: %+v", call)
					}
				case ModelEventKindTurnFinished:
					finishes++
					if event.FinishReason != tt.wantFinish || event.OutputTokens != tt.wantTokens {
						t.Errorf("finish = %q, tokens = %d", event.FinishReason, event.OutputTokens)
					}
				}
				return nil
			})
			wantFinishes := 0
			if tt.wantFinish != "" {
				wantFinishes = 1
			}
			if !errors.Is(err, tt.wantErr) || tools != tt.wantTools || finishes != wantFinishes {
				t.Fatalf("err=%v, tools=%d, finishes=%d; want %v, %d, %d", err, tools, finishes, tt.wantErr, tt.wantTools, wantFinishes)
			}
		})
	}
}

// A response that ends inside a tool call's arguments ended normally. The cut-off
// call must be reported on TurnFinished and never run, and the stream must not
// fail as a lost connection.
func TestOpenAIChatOutputLimitInsideToolCall(t *testing.T) {
	const writeOpen = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_w","function":{"name":"Write","arguments":"{\"path\":\"/srv/app.py\",\"contents\":\"import os"}}]}}]}` + "\n\n"
	const writeNameOnly = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_w","function":{"name":"Write","arguments":""}}]}}]}` + "\n\n"
	const writeWhole = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_w","function":{"name":"Write","arguments":"{\"path\":\"a\",\"contents\":\"b\"}"}}]}}]}` + "\n\n"
	const readThenWriteOpen = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_r","function":{"name":"Read","arguments":"{\"path\":\"a\"}"}}]}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_w","function":{"name":"Write","arguments":"{\"path\":\"b\",\"cont"}}]}}]}` + "\n\n"
	finish := func(reason string) string {
		return `data: {"choices":[{"delta":{},"finish_reason":"` + reason + `"}]}` + "\n\n"
	}
	const usage = `data: {"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":4096}}` + "\n\n"
	const done = "data: [DONE]\n\n"

	for _, tt := range []struct {
		name, stream  string
		wantTools     []string
		wantFinish    string
		wantTruncated string
		wantPath      string
	}{
		{name: "length", stream: writeOpen + finish("length") + usage + done, wantFinish: "length", wantTruncated: "Write", wantPath: "/srv/app.py"},
		{name: "relay reports tool_calls", stream: writeOpen + finish("tool_calls") + usage + done, wantFinish: "length", wantTruncated: "Write", wantPath: "/srv/app.py"},
		{name: "done without finish reason", stream: writeOpen + done, wantFinish: "length", wantTruncated: "Write", wantPath: "/srv/app.py"},
		{name: "cut off before any argument", stream: writeNameOnly + finish("length") + done, wantFinish: "length", wantTruncated: "Write"},
		{name: "earlier complete call still runs", stream: readThenWriteOpen + finish("length") + done, wantTools: []string{"Read"}, wantFinish: "length", wantTruncated: "Write", wantPath: "b"},
		{name: "complete call at the limit runs", stream: writeWhole + finish("length") + done, wantTools: []string{"Write"}, wantFinish: "length"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			adapter := &OpenAIAdapter{client: relayStreamTestClient(strings.NewReader(tt.stream))}
			var tools []string
			var finished []ModelEvent
			err := adapter.streamChatCompletions(context.Background(), StreamRequest{
				OpenAIEndpoint: "/v1/chat/completions", ModelCallID: "call-test",
				Tools: []json.RawMessage{
					json.RawMessage(`{"type":"function","function":{"name":"Read","parameters":{"type":"object","properties":{}}}}`),
					json.RawMessage(`{"type":"function","function":{"name":"Write","parameters":{"type":"object","properties":{}}}}`),
				},
			}, "https://relay.invalid", "test", "deepseek-v4.1-flash", 0, false, func(event ModelEvent) error {
				switch event.Kind {
				case ModelEventKindToolLikeCompleted:
					tools = append(tools, event.ToolInvocation.ToolName)
				case ModelEventKindTurnFinished:
					finished = append(finished, event)
				}
				return nil
			})
			if err != nil {
				t.Fatalf("stream error = %v, want none", err)
			}
			if strings.Join(tools, ",") != strings.Join(tt.wantTools, ",") {
				t.Fatalf("tools run = %v, want %v", tools, tt.wantTools)
			}
			if len(finished) != 1 || finished[0].FinishReason != tt.wantFinish {
				t.Fatalf("TurnFinished = %+v, want one with %q", finished, tt.wantFinish)
			}
			truncated := finished[0].TruncatedToolCall
			if tt.wantTruncated == "" {
				if truncated != nil {
					t.Fatalf("truncated tool = %+v, want none", truncated)
				}
				return
			}
			if truncated == nil || truncated.ToolName != tt.wantTruncated || truncated.Path != tt.wantPath || truncated.CallID == "" {
				t.Fatalf("truncated tool = %+v, want %s on %q", truncated, tt.wantTruncated, tt.wantPath)
			}
		})
	}
}

// Arguments that are broken rather than cut off are still an error.
func TestOpenAIChatMalformedToolArgumentsStillFail(t *testing.T) {
	stream := `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"Read","arguments":"{\"path\" \"a\"}"}}]}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n"
	adapter := &OpenAIAdapter{client: relayStreamTestClient(strings.NewReader(stream))}
	err := adapter.streamChatCompletions(context.Background(), StreamRequest{
		OpenAIEndpoint: "/v1/chat/completions", ModelCallID: "call-test",
		Tools: []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"Read","parameters":{"type":"object","properties":{}}}}`)},
	}, "https://relay.invalid", "test", "gpt-test", 0, false, func(ModelEvent) error { return nil })
	if !errors.Is(err, ErrIncompleteToolCallArgs) {
		t.Fatalf("stream error = %v, want ErrIncompleteToolCallArgs", err)
	}
}

func TestCompletedOpenAIToolArgsJSON(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
		wantSub string // 期望输出中包含的片段（为空则不检查）
	}{
		{
			name:  "正常对象",
			input: `{"paths": ["e:\\MyProject\\a.go", "b.go"]}`,
		},
		{
			name:  "空参数",
			input: ``,
		},
		{
			name:    "非对象",
			input:   `null`,
			wantErr: true,
		},
		{
			name:    "残缺JSON",
			input:   `{"paths": ["e:\MyProject`,
			wantErr: true,
		},
		{
			// 真实故障样本：上游模型重复拼接多份对象草稿，前三份 Windows 路径反斜杠漏转义
			name: "重复对象草稿+漏转义",
			input: `{"paths": ["e:\MyProject\cursor-byok\frontend\src\components\DelegationTaskStrip.vue"]}` +
				`{"paths": ["e:\MyProject\cursor-byok\frontend\src\components\DelegationTaskStrip.vue"]}` +
				`{"paths": ["e:\MyProject\cursor-byok\frontend\src\components\DelegationTaskStrip.vue"]}` +
				`{"paths": ["e:\\MyProject\\cursor-byok\\frontend\\src\\components\\DelegationTaskStrip.vue"]}`,
			wantSub: `e:\\MyProject\\cursor-byok\\frontend\\src\\components\\DelegationTaskStrip.vue`,
		},
		{
			// 单个漏转义路径：修复反斜杠后应可解析
			name:    "单个漏转义路径",
			input:   `{"pattern": "e:\MyProject\x"}`,
			wantSub: `e:\\MyProject\\x`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			acc := &openAIToolAccumulator{Name: "ReadLints"}
			_, _ = acc.Args.WriteString(tt.input)
			out, err := completedOpenAIToolArgsJSON(acc)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("期望解析失败，实际成功: %s", out)
				}
				return
			}
			if err != nil {
				t.Fatalf("解析失败: %v", err)
			}
			if tt.wantSub != "" && !strings.Contains(string(out), tt.wantSub) {
				t.Fatalf("输出缺少期望片段 %q，实际: %s", tt.wantSub, out)
			}
		})
	}
}

func TestRepairOpenAIToolArgsEscapes(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{`e:\MyProject\x`, `e:\\MyProject\\x`}, // 非法转义补斜杠
		{`e:\\MyProject`, `e:\\MyProject`},     // 合法转义不变
		{`line\nbreak`, `line\nbreak`},         // 合法 \n 不变
		{`\u4e2d\u6587`, `\u4e2d\u6587`},       // unicode 转义不变
		{`a\\b\M`, `a\\b\\M`},                  // 合法对 + 非法单
	}
	for _, c := range cases {
		if got := repairOpenAIToolArgsEscapes(c.in); got != c.want {
			t.Fatalf("repair(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
