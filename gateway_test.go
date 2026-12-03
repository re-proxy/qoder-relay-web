package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// withFakeUpstream 把 openChat 换成可控的假上游，测试结束后恢复。
//
// 有了这层，就能在不联网、不碰真实账号的前提下，端到端确认「客户端到底收到
// 什么」——这正是原先出问题的地方：客户端收到 200 假成功，或者收到 403 被
// 误判成凭据失效。
func withFakeUpstream(t *testing.T, fn func(ctx context.Context, req ChatRequest) (<-chan chatEvent, error)) {
	t.Helper()
	prev := openChat
	openChat = fn
	t.Cleanup(func() { openChat = prev })
}

func newGatewayTestApp(t *testing.T) *App {
	t.Helper()
	app, err := newApp(Config{
		AdminPassword: "test",
		DataDir:       t.TempDir(),
		MasterKey:     "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
	})
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	t.Cleanup(app.cancel)
	if _, err := app.store.UpsertAccount(Account{
		Edition:       "domestic",
		Name:          "fake",
		UID:           "uid-fake",
		SecurityToken: "token-fake",
		Status:        "active",
		CreatedAt:     1,
	}); err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}
	return app
}

// fastRetry 把排队退避压到毫秒级，测试才不用真的等满上游要求的 30 秒。
// 退避逻辑本身由 TestRetryWaitClamps 单独覆盖。
func fastRetry(t *testing.T) {
	t.Helper()
	prevMax, prevBudget, prevDefault := maxRetryAfter, totalRetryWait, defaultRetryAfter
	maxRetryAfter = 30 * time.Millisecond
	totalRetryWait = 60 * time.Millisecond
	defaultRetryAfter = 5 * time.Millisecond
	t.Cleanup(func() {
		maxRetryAfter, totalRetryWait, defaultRetryAfter = prevMax, prevBudget, prevDefault
	})
}

func postChat(t *testing.T, app *App, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	app.handleChatCompletions(w, req)
	return w
}

const chatBodyNonStream = `{"model":"dfmodel","messages":[{"role":"user","content":"你好"}]}`
const chatBodyStream = `{"model":"dfmodel","stream":true,"messages":[{"role":"user","content":"你好"}]}`

// 核心回归：排队错误必须以 429 回给客户端。
// 以前是 403，客户端（DSH / OpenAI SDK / Anthropic SDK）一律读成
// 「API key is invalid」，用户看到的就是一句毫无线索的鉴权报错。
func TestHandlerQueueReturns429(t *testing.T) {
	fastRetry(t)
	app := newGatewayTestApp(t)
	withFakeUpstream(t, func(ctx context.Context, req ChatRequest) (<-chan chatEvent, error) {
		ch := make(chan chatEvent, 1)
		ch <- chatEvent{Type: "error", Error: errMsgQueue, Status: http.StatusForbidden}
		close(ch)
		return ch, nil
	})

	w := postChat(t, app, chatBodyNonStream)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("非流式排队状态码 = %d, 期望 429（响应体 %s）", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Retry-After"); got != "30" {
		t.Errorf("Retry-After = %q, 期望 30", got)
	}
	if strings.Contains(w.Body.String(), "API key") {
		t.Errorf("响应体不该出现鉴权措辞: %s", w.Body.String())
	}
}

// 关键回归：进流的排队错误也必须能被客户端识别成 429，而不是一句无状态码的话。
func TestHandlerStreamQueueReports429InStream(t *testing.T) {
	fastRetry(t)
	app := newGatewayTestApp(t)
	withFakeUpstream(t, func(ctx context.Context, req ChatRequest) (<-chan chatEvent, error) {
		ch := make(chan chatEvent, 2)
		ch <- chatEvent{Type: "error", Error: errMsgQueue, Status: http.StatusForbidden}
		close(ch)
		return ch, nil
	})

	w := postChat(t, app, chatBodyStream)
	// 首事件预读会把错误提前到响应头之前，所以这里应当是 429 而不是 200。
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("流式排队状态码 = %d, 期望 429（响应体 %s）", w.Code, w.Body.String())
	}
}

// 真正的上游 401 描述的是「本代理挂的账号」，不是调用方的 Key。
// 以前它会被原样透传，客户端于是报「API key is invalid」——完全指错了方向。
func TestHandlerUpstream401IsNotPassedThrough(t *testing.T) {
	app := newGatewayTestApp(t)
	withFakeUpstream(t, func(ctx context.Context, req ChatRequest) (<-chan chatEvent, error) {
		return nil, &upstreamError{Status: http.StatusUnauthorized, Message: "token 已过期"}
	})

	w := postChat(t, app, chatBodyNonStream)
	if w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden {
		t.Fatalf("上游 401 不该原样透传（客户端会误判成自己的 Key 无效），得到 %d", w.Code)
	}
	if w.Code != http.StatusBadGateway {
		t.Errorf("状态码 = %d, 期望 502", w.Code)
	}
	// 原始原因必须保留，否则排障时什么都看不到。
	if !strings.Contains(w.Body.String(), "token 已过期") {
		t.Errorf("响应体应保留上游原因: %s", w.Body.String())
	}
}

// 成功路径不能被这次改动影响：正常的流仍要原样返回内容。
func TestHandlerSuccessPathUnchanged(t *testing.T) {
	app := newGatewayTestApp(t)
	withFakeUpstream(t, func(ctx context.Context, req ChatRequest) (<-chan chatEvent, error) {
		ch := make(chan chatEvent, 4)
		ch <- chatEvent{Type: "content", Text: "你好"}
		ch <- chatEvent{Type: "usage", Usage: &TokenUsage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5}}
		close(ch)
		return ch, nil
	})

	w := postChat(t, app, chatBodyNonStream)
	if w.Code != http.StatusOK {
		t.Fatalf("成功请求状态码 = %d, 期望 200（%s）", w.Code, w.Body.String())
	}
	var body struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
	if len(body.Choices) != 1 || body.Choices[0].Message.Content != "你好" {
		t.Fatalf("内容丢失: %+v", body.Choices)
	}
	if body.Choices[0].FinishReason != "stop" {
		t.Errorf("finish_reason = %q, 期望 stop", body.Choices[0].FinishReason)
	}
}

// 排队应当被退避重试，而不是立刻失败。
// 这里让前两次返回排队、第三次成功，客户端应当拿到正常结果。
func TestHandlerRetriesQueueWithBackoff(t *testing.T) {
	fastRetry(t)
	app := newGatewayTestApp(t)
	var calls int32
	withFakeUpstream(t, func(ctx context.Context, req ChatRequest) (<-chan chatEvent, error) {
		n := atomic.AddInt32(&calls, 1)
		ch := make(chan chatEvent, 4)
		if n <= 2 {
			ch <- chatEvent{Type: "error", Status: http.StatusForbidden, Error: `上游 HTTP 403: {"code":"10605","subCode":"RESOURCE_LIMIT","retryAfterSeconds":1}`}
			close(ch)
			return ch, nil
		}
		ch <- chatEvent{Type: "content", Text: "终于排上了"}
		close(ch)
		return ch, nil
	})

	w := postChat(t, app, chatBodyNonStream)

	if w.Code != http.StatusOK {
		t.Fatalf("退避重试后应成功，得到 %d（%s）", w.Code, w.Body.String())
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Errorf("上游被调用 %d 次，期望 3 次（前两次排队、第三次成功）", got)
	}
	if !strings.Contains(w.Body.String(), "终于排上了") {
		t.Errorf("重试成功后内容丢失: %s", w.Body.String())
	}
}

// 排队等待的总预算耗尽后要正常失败，不能无限重试把客户端拖死。
func TestHandlerGivesUpAfterRetryBudget(t *testing.T) {
	fastRetry(t)
	app := newGatewayTestApp(t)
	var calls int32
	withFakeUpstream(t, func(ctx context.Context, req ChatRequest) (<-chan chatEvent, error) {
		atomic.AddInt32(&calls, 1)
		ch := make(chan chatEvent, 1)
		ch <- chatEvent{Type: "error", Status: http.StatusForbidden, Error: errMsgQueue}
		close(ch)
		return ch, nil
	})

	w := postChat(t, app, chatBodyNonStream)

	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("预算耗尽后状态码 = %d, 期望 429（%s）", w.Code, w.Body.String())
	}
	if got := atomic.LoadInt32(&calls); got > 6 {
		t.Errorf("重试 %d 次，超出总预算后应停止", got)
	}
}

// 排队重试不能把账号打进鉴权冷却，否则一次排队就毁掉一个健康账号。
func TestHandlerQueueKeepsAccountUsable(t *testing.T) {
	fastRetry(t)
	app := newGatewayTestApp(t)
	withFakeUpstream(t, func(ctx context.Context, req ChatRequest) (<-chan chatEvent, error) {
		return nil, &upstreamError{Status: http.StatusForbidden, Message: errMsgQueue}
	})

	_ = postChat(t, app, chatBodyNonStream)

	accounts := app.store.Accounts("domestic")
	if len(accounts) != 1 {
		t.Fatalf("账号数 = %d", len(accounts))
	}
	if accounts[0].Status == "needs_relogin" {
		t.Error("排队不该把账号标成需要重新登录")
	}
}

// 非流式请求绝不能把上游硬失败伪装成 HTTP 200 + 空内容。
func TestHandlerNoFakeSuccessOnEmptyStream(t *testing.T) {
	app := newGatewayTestApp(t)
	withFakeUpstream(t, func(ctx context.Context, req ChatRequest) (<-chan chatEvent, error) {
		ch := make(chan chatEvent, 1)
		ch <- chatEvent{Type: "error", Status: 0, Error: "上游未返回任何内容（可能被风控、模型不可用或计划受限）"}
		close(ch)
		return ch, nil
	})

	w := postChat(t, app, chatBodyNonStream)
	if w.Code == http.StatusOK {
		t.Fatalf("空流失败不能回 200（响应体 %s）", w.Body.String())
	}
}

// 保证测试辅助函数本身没吃掉响应体（回归保护）。
func TestRecorderBodyReadable(t *testing.T) {
	w := httptest.NewRecorder()
	w.WriteHeader(http.StatusTeapot)
	_, _ = io.WriteString(w, "x")
	if w.Body.Len() != 1 || w.Code != http.StatusTeapot {
		t.Fatal("httptest.ResponseRecorder 行为异常")
	}
}
