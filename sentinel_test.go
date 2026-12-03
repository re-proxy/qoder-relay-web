package main

import (
	"context"
	"testing"
)

const harnessOpener = "You are an AI agent powered by DeepSeek Harness."

// 上游只在这一整句（大小写敏感、带句尾句点）出现时拒绝；换词、改大小写、
// 去句点都可以通过。这里锁住这个事实，避免以后误把匹配放宽。
func TestSanitizeTextMatchesExactSentence(t *testing.T) {
	cases := []struct {
		name string
		in   string
		hit  bool
	}{
		{"原文", harnessOpener, true},
		{"句中嵌入", "Be brief. " + harnessOpener + " Answer in JSON.", true},
		{"句尾多空格", harnessOpener + "   ", true},
		{"出现两次", harnessOpener + " " + harnessOpener, true},
		{"小写", "you are an ai agent powered by deepseek harness.", false},
		{"去掉句点", "You are an AI agent powered by DeepSeek Harness", false},
		{"换掉产品名", "You are an AI agent powered by DeepSeek Toolkit.", false},
		{"无关文本", "You are a helpful AI assistant.", false},
		{"空串", "", false},
	}
	for _, c := range cases {
		got, hit := sanitizeText(c.in)
		if hit != c.hit {
			t.Errorf("%s: hit = %v, 期望 %v", c.name, hit, c.hit)
			continue
		}
		if hit && got == c.in {
			t.Errorf("%s: 命中却没改写", c.name)
		}
		if hit && containsAny(got, harnessOpener) {
			t.Errorf("%s: 改写后仍含触发句: %q", c.name, got)
		}
		if !hit && got != c.in {
			t.Errorf("%s: 未命中却被改动: %q -> %q", c.name, c.in, got)
		}
	}
}

// 改写必须保留其余内容，不能把整段系统提示吞掉。
func TestSanitizeTextPreservesSurroundingText(t *testing.T) {
	in := "You are a coding agent.\n\n" + harnessOpener + "\n\nBe concise."
	got, hit := sanitizeText(in)
	if !hit {
		t.Fatal("应当命中")
	}
	if !containsAny(got, "You are a coding agent.", "Be concise.") {
		t.Errorf("上下文丢失: %q", got)
	}
}

// 只改 system / developer；user 消息里的同样文本上游放行，不该动用户原文。
func TestSanitizeMessagesOnlyTouchesSystemRoles(t *testing.T) {
	msgs := []ChatMessage{
		{Role: "system", Content: harnessOpener},
		{Role: "developer", Content: harnessOpener},
		{Role: "user", Content: harnessOpener},
		{Role: "assistant", Content: harnessOpener},
		{Role: "system", Content: "You are a helpful assistant."},
	}
	out, replaced := sanitizeMessages(msgs)
	if replaced != 2 {
		t.Fatalf("改写条数 = %d, 期望 2", replaced)
	}
	if s, _ := out[0].Content.(string); s == harnessOpener {
		t.Error("system 未改写")
	}
	if s, _ := out[1].Content.(string); s == harnessOpener {
		t.Error("developer 未改写")
	}
	if s, _ := out[2].Content.(string); s != harnessOpener {
		t.Error("user 不该被改写")
	}
	if s, _ := out[3].Content.(string); s != harnessOpener {
		t.Error("assistant 不该被改写")
	}
	if s, _ := out[4].Content.(string); s != "You are a helpful assistant." {
		t.Error("无关 system 不该被改写")
	}
	// 入参不能被就地修改，避免影响调用方复用。
	if s, _ := msgs[0].Content.(string); s != harnessOpener {
		t.Error("原切片被就地修改了")
	}
}

// 多模态分片里的 text 也要处理。
func TestSanitizeContentMultipart(t *testing.T) {
	content := []any{
		map[string]any{"type": "text", "text": harnessOpener},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "http://x/y.png"}},
	}
	out, hit := sanitizeContent(content)
	if !hit {
		t.Fatal("应当命中")
	}
	parts, ok := out.([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("结构被破坏: %#v", out)
	}
	if text, _ := parts[0].(map[string]any)["text"].(string); text == harnessOpener {
		t.Error("分片文本未改写")
	}
	// 非文本分片必须原样保留
	if _, ok := parts[1].(map[string]any)["image_url"]; !ok {
		t.Error("图片分片丢失")
	}
	// 原分片不能被就地修改
	if text, _ := content[0].(map[string]any)["text"].(string); text != harnessOpener {
		t.Error("原分片被就地修改了")
	}
}

// 经过 openStream 之后，上游真正拿到的消息里不应再有触发句。
func TestOpenStreamSanitizesSystemPrompt(t *testing.T) {
	app := newGatewayTestApp(t)
	var got []ChatMessage
	withFakeUpstream(t, func(ctx context.Context, req ChatRequest) (<-chan chatEvent, error) {
		got = req.Messages
		ch := make(chan chatEvent, 1)
		ch <- chatEvent{Type: "content", Text: "ok"}
		close(ch)
		return ch, nil
	})

	call := callSpec{
		edition:  "domestic",
		model:    "dfmodel",
		messages: []ChatMessage{{Role: "system", Content: harnessOpener}, {Role: "user", Content: "hi"}},
	}
	if _, _, err := app.openStream(context.Background(), call); err != nil {
		t.Fatalf("openStream: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("上游收到 %d 条消息", len(got))
	}
	if s, _ := got[0].Content.(string); containsAny(s, harnessOpener) {
		t.Errorf("上游仍会收到触发句: %q", s)
	}
	if s, _ := got[1].Content.(string); s != "hi" {
		t.Errorf("user 消息被改动: %q", s)
	}
}

// 开关关掉时必须原样转发，方便上游解除限制后回到透明代理。
func TestOpenStreamKeepsPromptWhenDisabled(t *testing.T) {
	app := newGatewayTestApp(t)
	app.cfg.DisableSentinelSanitize = true
	var got []ChatMessage
	withFakeUpstream(t, func(ctx context.Context, req ChatRequest) (<-chan chatEvent, error) {
		got = req.Messages
		ch := make(chan chatEvent, 1)
		ch <- chatEvent{Type: "content", Text: "ok"}
		close(ch)
		return ch, nil
	})

	call := callSpec{
		edition:  "domestic",
		model:    "dfmodel",
		messages: []ChatMessage{{Role: "system", Content: harnessOpener}, {Role: "user", Content: "hi"}},
	}
	if _, _, err := app.openStream(context.Background(), call); err != nil {
		t.Fatalf("openStream: %v", err)
	}
	if s, _ := got[0].Content.(string); s != harnessOpener {
		t.Errorf("开关关闭时不该改写，得到 %q", s)
	}
}
