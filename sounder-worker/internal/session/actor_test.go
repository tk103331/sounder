package session

import (
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"

	"github.com/getsounder/sounder-worker/internal/protocol"
)

func TestForwardThinkingEvents(t *testing.T) {
	a := &Actor{subs: make(map[uint64]chan protocol.Envelope)}
	ch, cancel := a.Subscribe(0)
	defer cancel()

	a.forward(agent.MessageUpdateEvent{AssistantMessageEvent: ai.ThinkingStartEvent{}})
	a.forward(agent.MessageUpdateEvent{AssistantMessageEvent: ai.ThinkingDeltaEvent{Delta: "先看目录"}})
	a.forward(agent.MessageUpdateEvent{AssistantMessageEvent: ai.ThinkingEndEvent{Content: "先看目录"}})

	want := []struct {
		typ  string
		key  string
		text string
	}{
		{protocol.TypeThinkingStart, "", ""},
		{protocol.TypeThinkingDelta, "delta", "先看目录"},
		{protocol.TypeThinkingEnd, "text", "先看目录"},
	}
	for i, w := range want {
		select {
		case env := <-ch:
			if env.Type != w.typ {
				t.Fatalf("event %d type = %q, want %q", i, env.Type, w.typ)
			}
			if w.key != "" && env.Payload[w.key] != w.text {
				t.Fatalf("event %d payload[%q] = %v, want %q", i, w.key, env.Payload[w.key], w.text)
			}
		case <-time.After(time.Second):
			t.Fatalf("event %d timed out", i)
		}
	}
}

func TestForwardToolTitle(t *testing.T) {
	a := &Actor{subs: make(map[uint64]chan protocol.Envelope)}
	ch, cancel := a.Subscribe(0)
	defer cancel()
	a.forward(agent.ToolExecutionStartEvent{ToolCallID: "call-1", ToolName: "bash", ToolLabel: "运行终端命令"})
	select {
	case env := <-ch:
		if env.Type != protocol.TypeToolStart || env.Payload["title"] != "运行终端命令" || env.Payload["tool"] != "bash" {
			t.Fatalf("tool start payload = %#v", env.Payload)
		}
	case <-time.After(time.Second):
		t.Fatal("tool start event timed out")
	}
}
