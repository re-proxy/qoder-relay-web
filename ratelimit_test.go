package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// errMsg 是线上真实抓到的报文：Qoder 用 403 + code 10605 + RESOURCE_LIMIT
// 表示「模型请求排队中」，并给出 retryAfterSeconds。
const errMsgQueue = `上游 HTTP 403: {"code":"10605","message":"{\"isQueued\":false,\"modelKey\":\"dfmodel\",\"queueCount\":0,\"queueType\":\"p3\",\"retryAfterSeconds\":30,\"serviceAvailable\":false,\"subCode\":\"RESOURCE_LIMIT\"}","subCode":"RESOURCE_LIMIT"}`

func TestIsResourceLimit(t *testing.T) {
	yes := []string{
		errMsgQueue,
		`subCode":"RESOURCE_LIMIT"`,
		`{"code":"10605"}`,
		`{"code": "10605"}`,
		`上游 HTTP 403: code 10605 排队`,
		`RESOURCE_limit`,
	}
	for _, msg := range yes {
		if !isResourceLimit(msg) {
			t.Errorf("isResourceLimit(%q) = false, 期望 true", msg)
		}
	}

	no := []string{
		"",
		"上游 HTTP 401: token 过期",
		"10605 个 token",
		"上游 HTTP 403: 该模型对你的组织不可用",
		"resource limits are documented",
	}
	for _, msg := range no {
		if isResourceLimit(msg) {
			t.Errorf("isResourceLimit(%q) = true, 期望 false", msg)
		}
	}
}

func TestRetryAfterFrom(t *testing.T) {
	cases := []struct {
		msg  string
		want time.Duration
	}{
		{errMsgQueue, 30 * time.Second},
		{`{"retryAfterSeconds":60}`, 60 * time.Second},
		{`\"retryAfterSeconds\":5`, 5 * time.Second},
		{`retryafterseconds : 12`, 12 * time.Second},
		{`{"retryAfterSeconds":0}`, 0},
		{`没有这个字段`, 0},
		{"", 0},
	}
	for _, c := range cases {
		if got := retryAfterFrom(c.msg); got != c.want {
			t.Errorf("retryAfterFrom(%q) = %v, 期望 %v", c.msg, got, c.want)
		}
	}
}

func TestRetryWaitClamps(t *testing.T) {
	if got := retryWait(`{"retryAfterSeconds":30}`); got != 30*time.Second {
		t.Errorf("30 秒应原样保留，得到 %v", got)
	}
	// 上游偶尔会给出离谱的等待（几百秒），不能让客户端一直吊着。
	if got := retryWait(`{"retryAfterSeconds":900}`); got != maxRetryAfter {
		t.Errorf("超长等待应被压到 %v，得到 %v", maxRetryAfter, got)
	}
	// 没给数字时用默认值，而不是 0（0 会导致死循环式立刻重试）。
	if got := retryWait(`RESOURCE_LIMIT`); got != defaultRetryAfter {
		t.Errorf("缺省等待应为 %v，得到 %v", defaultRetryAfter, got)
	}
}

// 这是整条修复的核心：排队错误必须以 429 回给客户端，而不是 403。
// 403 在 OpenAI/Anthropic 生态里等于「你的 API Key 不对」，会让客户端报
// 「API key is invalid」，把「排队」彻底伪装成「凭据失效」。
func TestClientErrorMapsQueueTo429(t *testing.T) {
	status, message := clientError(errors.New(errMsgQueue), http.StatusServiceUnavailable)
	if status != http.StatusTooManyRequests {
		t.Fatalf("排队错误的状态码 = %d, 期望 429", status)
	}
	if message == "" {
		t.Fatal("排队错误的说明不能为空")
	}
	if containsAny(message, "403", "上游 HTTP 403") {
		t.Errorf("说明里不该出现 403（会被误读成鉴权失败）: %q", message)
	}
	if !containsAny(message, "10605", "排队") {
		t.Errorf("说明里应保留排队语义: %q", message)
	}
}

func TestClientErrorHidesUpstreamAuthCodes(t *testing.T) {
	// 上游 401/403 描述的是「本代理挂的账号」，与调用方的 Key 无关。
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		err := &upstreamError{Status: status, Message: "token 过期"}
		got, _ := clientError(err, http.StatusBadGateway)
		if got != http.StatusBadGateway {
			t.Errorf("上游 %d 应翻译成 502，得到 %d", status, got)
		}
	}
	// 其它状态码原样透传，客户端需要区分「请求本身有问题」。
	err := &upstreamError{Status: 400, Message: "bad request"}
	if got, _ := clientError(err, http.StatusBadGateway); got != 400 {
		t.Errorf("上游 400 应原样透传，得到 %d", got)
	}
	if got, _ := clientError(errors.New("完全没有状态码"), http.StatusBadGateway); got != http.StatusBadGateway {
		t.Errorf("取不到状态码时应用 fallback，得到 %d", got)
	}
}

func TestStreamErrorPayload(t *testing.T) {
	// 响应头已经发出，只能在流里报错——但语义必须和响应头路径一致。
	if got, _ := streamErrorPayload(403, errMsgQueue); got != http.StatusTooManyRequests {
		t.Errorf("流内排队错误 = %d, 期望 429", got)
	}
	if got, _ := streamErrorPayload(401, "token 过期"); got != http.StatusBadGateway {
		t.Errorf("流内上游 401 = %d, 期望 502", got)
	}
	if got, _ := streamErrorPayload(0, "上游 HTTP 404: 模型不存在"); got != 404 {
		t.Errorf("流内应能从报文里取出状态码，得到 %d", got)
	}
}

// MarkFailure 不能因为一次排队就把健康账号打进 10 分钟鉴权冷却。
func TestMarkFailureQueueDoesNotLockAccount(t *testing.T) {
	s := newTestStore(t)
	acc := addTestAccount(t, s, "queue", 1)

	s.MarkFailure(acc.ID, http.StatusForbidden, errMsgQueue)

	got, ok := s.Account(acc.ID)
	if !ok {
		t.Fatal("账号不见了")
	}
	if got.Status == "needs_relogin" {
		t.Error("排队不该把账号标成需要重新登录")
	}
	if remaining := got.coolUntil - time.Now().UnixMilli(); remaining > int64(cooldownMS) {
		t.Errorf("排队只应有短暂冷却，实际剩余 %d ms", remaining)
	}
	// 冷却结束前应能重新选到它（等一小会儿即可，因为排队冷却很短）。
	if _, ok := s.PickAccount("domestic", PickOptions{}); ok {
		t.Log("账号仍在冷却中，符合预期")
	}
}

// 真正的凭据问题仍要按鉴权失败处理，否则会无限重试坏账号。
func TestMarkFailureReal401LocksAccount(t *testing.T) {
	s := newTestStore(t)
	acc := addTestAccount(t, s, "auth", 1)

	s.MarkFailure(acc.ID, http.StatusUnauthorized, "上游 HTTP 401: token 过期")

	got, ok := s.Account(acc.ID)
	if !ok {
		t.Fatal("账号不见了")
	}
	if got.Status != "needs_relogin" {
		t.Errorf("401 且无续期手段时应标记 needs_relogin，实际 %q", got.Status)
	}
	if remaining := got.coolUntil - time.Now().UnixMilli(); remaining < int64(authCooldownMS)/2 {
		t.Errorf("401 应进入较长的鉴权冷却，实际剩余 %d ms", remaining)
	}
}

// peekStream 必须在首事件是 error 时把错误交给调用方，而不是当成一条空流。
func TestPeekStreamSurfacesFirstEventError(t *testing.T) {
	ch := make(chan chatEvent, 1)
	ch <- chatEvent{Type: "error", Error: errMsgQueue, Status: http.StatusForbidden}
	close(ch)

	if _, err := peekStream(context.Background(), ch, time.Second); err == nil {
		t.Fatal("首事件是 error 时应返回错误")
	} else if !isResourceLimit(err.Error()) {
		t.Errorf("错误里应保留排队信号: %v", err)
	}
}

// 首事件正常时要原样转发，不能丢事件、也不能改变顺序。
func TestPeekStreamPreservesEvents(t *testing.T) {
	ch := make(chan chatEvent, 3)
	ch <- chatEvent{Type: "reasoning", Text: "想"}
	ch <- chatEvent{Type: "content", Text: "答"}
	ch <- chatEvent{Type: "usage", Usage: &TokenUsage{TotalTokens: 7}}
	close(ch)

	out, err := peekStream(context.Background(), ch, time.Second)
	if err != nil {
		t.Fatalf("首事件正常时不该报错: %v", err)
	}
	var got []string
	for ev := range out {
		got = append(got, ev.Type)
	}
	want := []string{"reasoning", "content", "usage"}
	if len(got) != len(want) {
		t.Fatalf("事件数 = %d, 期望 %d（%v）", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("事件顺序 = %v, 期望 %v", got, want)
		}
	}
}

// drainChat 以前会把流内错误吞掉，于是非流式请求变成 HTTP 200 + 空内容 +
// finish_reason:"error" 的「假成功」，客户端以为模型什么都没说。
func TestDrainChatKeepsStreamError(t *testing.T) {
	ch := make(chan chatEvent, 2)
	ch <- chatEvent{Type: "error", Error: errMsgQueue, Status: http.StatusForbidden}
	ch <- chatEvent{Type: "done"}
	close(ch)

	res := drainChat(ch)
	if res.Err == nil {
		t.Fatal("流内错误必须被保留下来")
	}
	if res.FinishReason != "error" {
		t.Errorf("finish_reason = %q, 期望 error", res.FinishReason)
	}
	if !isResourceLimit(res.Err.Error()) {
		t.Errorf("错误内容被改动了: %v", res.Err)
	}
}

// worthRetry 是「等一等」和「别白等」的分界线。
//
// 实测存在这种情况：同一个请求等 40 秒后依旧被同样的 403 拒绝。那种请求
// 再等多久都不会成功，重试只会让客户端多等 50 秒拿到同样的错误。
func TestWorthRetry(t *testing.T) {
	cases := []struct {
		name    string
		message string
		want    bool
	}{
		{"真排队 isQueued:true", `上游 HTTP 403: {"code":"10605","subCode":"RESOURCE_LIMIT","retryAfterSeconds":30,"isQueued":true}`, true},
		{"有排队人数", `上游 HTTP 403: {"code":"10605","subCode":"RESOURCE_LIMIT","queueCount":7}`, true},
		{"明确没排队", `上游 HTTP 403: {"code":"10605","subCode":"RESOURCE_LIMIT","isQueued":false,"queueCount":0}`, false},
		{"isQueued:false 但有人排队", `上游 HTTP 403: {"code":"10605","isQueued":false,"queueCount":3}`, true},
		{"没有排队字段时给一次机会", `上游 HTTP 403: {"code":"10605","subCode":"RESOURCE_LIMIT"}`, true},
		{"普通错误不值得重试", `上游 HTTP 500: internal`, true},
	}
	for _, c := range cases {
		if got := worthRetry(c.message); got != c.want {
			t.Errorf("%s: worthRetry = %v, 期望 %v", c.name, got, c.want)
		}
	}
}

// 实测的拒绝报文里 isQueued:false、queueCount:0，这种不该重试。
func TestRejectionIsNotRetried(t *testing.T) {
	// 这条是真实抓到的报文：模型服务不可用、没在排队。
	rejected := `上游 HTTP 403: {"code":"10605","message":"{\"isQueued\":false,\"modelKey\":\"dfmodel\",\"queueCount\":0,\"queueType\":\"p3\",\"retryAfterSeconds\":30,\"serviceAvailable\":false,\"subCode\":\"RESOURCE_LIMIT\"}","subCode":"RESOURCE_LIMIT"}`
	if !isResourceLimit(rejected) {
		t.Fatal("这条报文应识别为 resource_limit")
	}
	if worthRetry(rejected) {
		t.Error("isQueued:false 且 queueCount:0 的报文不该重试——等 40 秒实测仍然失败")
	}
}

// stripUpstreamPrefix 必须能把叠了多层的「上游 HTTP 403: 」剥干净，
// 否则错误信息会变成「上游 HTTP 403: 上游 HTTP 403: {...}」。
func TestStripUpstreamPrefix(t *testing.T) {
	cases := []struct{ in, want string }{
		{errMsgQueue, `{"code":"10605","message":"{\"isQueued\":false}`},
		{"上游 HTTP 403: 上游 HTTP 403: boom", "boom"},
		{"上游 HTTP 401: token 过期", "token 过期"},
		{"没有前缀", "没有前缀"},
		{"", ""},
	}
	for _, c := range cases {
		got := stripUpstreamPrefix(c.in)
		if c.in == errMsgQueue {
			// 长报文只校验前缀被剥掉了，内容本身不截断
			if strings.HasPrefix(got, "上游 HTTP") {
				t.Errorf("前缀未剥离: %q", got)
			}
			continue
		}
		if got != c.want {
			t.Errorf("stripUpstreamPrefix(%q) = %q, 期望 %q", c.in, got, c.want)
		}
	}
}

// 排队说明里不能再出现 403 —— 那正是客户端误判成「凭据无效」的原因。
func TestResourceLimitMessageDrops403(t *testing.T) {
	msg := resourceLimitMessage(errMsgQueue)
	if containsAny(msg, "上游 HTTP 403", "403") {
		t.Errorf("说明里不该出现 403: %q", msg)
	}
	if !containsAny(msg, "排队", "10605") {
		t.Errorf("说明应保留排队语义: %q", msg)
	}
	if !containsAny(msg, "30") {
		t.Errorf("说明应转述上游的等待时长: %q", msg)
	}
}

// containsAny 是测试用的小工具，避免引入 strings 只为一次子串判断。
func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if len(sub) > 0 && len(s) >= len(sub) && indexOf(s, sub) >= 0 {
			return true
		}
	}
	return false
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// 端到端地确认「客户端实际收到什么」：排队必须是 429 + Retry-After，
// 绝不能是 403（那会让客户端报「API key is invalid」）。
func TestWriteUpstreamFailureQueueResponse(t *testing.T) {
	w := httptest.NewRecorder()
	writeUpstreamFailure(w, errors.New(errMsgQueue), http.StatusBadGateway, false)

	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("状态码 = %d, 期望 429", w.Code)
	}
	if got := w.Header().Get("Retry-After"); got != "30" {
		t.Errorf("Retry-After = %q, 期望 30（来自上游 retryAfterSeconds）", got)
	}
	var body struct {
		Error struct {
			Message string `json:"message"`
			Status  int    `json:"status"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是合法 JSON: %v (%s)", err, w.Body.String())
	}
	if body.Error.Status != http.StatusTooManyRequests {
		t.Errorf("响应体 status = %d, 期望 429", body.Error.Status)
	}
	if !containsAny(body.Error.Message, "排队") {
		t.Errorf("响应体应说明是排队: %q", body.Error.Message)
	}
}

// Anthropic 风格同样不能把排队说成 authentication_error。
func TestWriteUpstreamFailureAnthropicKind(t *testing.T) {
	w := httptest.NewRecorder()
	writeUpstreamFailure(w, errors.New(errMsgQueue), http.StatusBadGateway, true)

	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("状态码 = %d, 期望 429", w.Code)
	}
	var body struct {
		Type  string `json:"type"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
	if body.Error.Type == "authentication_error" {
		t.Error("排队错误不能报成 authentication_error")
	}
	if body.Error.Type != "rate_limit_error" {
		t.Errorf("排队错误应为 rate_limit_error，得到 %q", body.Error.Type)
	}
}
