package main

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

/*
上游的「排队 / 容量受限」信号。

Qoder 在模型排队、档位资源紧张或触发风控时，会在 SSE 里回一条 403 +
code 10605 + subCode RESOURCE_LIMIT 的报文，并带上 retryAfterSeconds 告诉
调用方多久后再来。这不是鉴权失败：账号是好的，只是这一刻排不上号。

旧实现把它当成普通 403 处理，于是同时踩了三个坑：

  1. 403 原样透传给客户端。AWS/OpenAI 生态里 403 等于「你的凭据不对」，
     DSH 之类的客户端看到 403 就直接报「API key 无效」，真实原因彻底丢失。
  2. MarkFailure 给账号打上 10 分钟鉴权冷却，甚至标记 needs_relogin，
     一次排队就把一个健康账号踢出了号池。
  3. retryAfterSeconds 完全没人读，客户端立刻重试，继续撞墙。

这里把识别、翻译和等待策略集中到一处。
*/

const (
	// resourceLimitCool 是排队/容量受限时账号的冷却时长。
	// 它远短于鉴权冷却（10 分钟），因为这个信号与账号本身无关。
	resourceLimitCool = 15 * time.Second
)

// 排队退避的时间参数。用变量而非常量，是为了让测试能把等待压到毫秒级，
// 不必真的等满上游要求的 30 秒。
var (
	// defaultRetryAfter 是上游没说等多久时的默认等待。
	defaultRetryAfter = 2 * time.Second

	// maxRetryAfter 是单次等待上限，避免把客户端吊太久。
	maxRetryAfter = 30 * time.Second

	// totalRetryWait 是一次请求里为排队等待预留的总预算。
	totalRetryWait = 50 * time.Second

	// firstEventTimeout 是「首事件预读」的等待上限。超过就退回直接流式转发。
	firstEventTimeout = 20 * time.Second
)

// retryAfterPattern 从错误文本里捞 retryAfterSeconds。上游报文可能被 JSON
// 转义过（\"retryAfterSeconds\":30），所以数字前允许出现少量非数字字符。
var retryAfterPattern = regexp.MustCompile(`(?i)retryafterseconds[^0-9]{0,4}(\d+)`)

// isQueuedPattern / queueCountPattern 用来判断这次 10605 到底是不是在排队。
//
// 上游对「模型排队」和「内容/风控拒绝」复用同一个 code 10605 + RESOURCE_LIMIT，
// 只有前者值得等。实测报文里排队与否由这两个字段区分：
//   - 真排队：isQueued 为 true 或 queueCount > 0
//   - 拒绝：  "isQueued":false,"queueCount":0
//
// 这个区分很关键：实测存在「等 40 秒后同一请求依旧失败」的情况，
// 那种请求再等多久都不会成功，重试只是白白拖长客户端等待。
var (
	isQueuedTruePattern   = regexp.MustCompile(`(?i)"isqueued"\s*:\s*true`)
	isQueuedFalsePattern  = regexp.MustCompile(`(?i)"isqueued"\s*:\s*false`)
	queueCountPattern     = regexp.MustCompile(`(?i)"queuecount"\s*:\s*(\d+)`)
)

// isResourceLimit 判断一段上游错误文本是否表示「排队 / 容量受限」。
func isResourceLimit(message string) bool {
	lower := strings.ToLower(message)
	if lower == "" {
		return false
	}
	if strings.Contains(lower, "resource_limit") {
		return true
	}
	// code 10605 是 Qoder 的「模型请求排队中」，只有带引号或 code 前缀时才算数，
	// 免得把正文里的普通数字（token 数之类）误判成信号。
	for _, form := range []string{`"code":"10605"`, `"code": "10605"`, `code 10605`, `code:10605`} {
		if strings.Contains(lower, form) {
			return true
		}
	}
	return false
}

// worthRetry 判断这次排队信号是否值得退避重试。
//
// 只有在确实排上队时才重试。上游明确说「没在排队」（isQueued:false 且
// queueCount:0）时，那是内容/风控层面的拒绝，等再久也不会变——立刻把真实
// 原因告诉客户端，比让它空等 30 秒后拿到同样的错误有用得多。
func worthRetry(message string) bool {
	// 上游报文可能是多层 JSON 转义（\"isQueued\":false），先归一化再匹配，
	// 否则正则里的引号对不上，判断就会失效。
	flat := strings.ReplaceAll(message, `\"`, `"`)
	if isQueuedTruePattern.MatchString(flat) {
		return true
	}
	if m := queueCountPattern.FindStringSubmatch(flat); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil {
			return n > 0
		}
	}
	// 上游没给排队字段时按「可能是瞬时排队」处理，给它一次机会。
	return !isQueuedFalsePattern.MatchString(flat)
}

// retryAfterFrom 取出上游要求的等待时长，取不到返回 0。
func retryAfterFrom(message string) time.Duration {
	m := retryAfterPattern.FindStringSubmatch(message)
	if m == nil {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n <= 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}

// retryWait 返回本次失败后实际应该等待的时长。
func retryWait(message string) time.Duration {
	wait := retryAfterFrom(message)
	if wait <= 0 {
		wait = defaultRetryAfter
	}
	if wait > maxRetryAfter {
		wait = maxRetryAfter
	}
	return wait
}

// sleepCtx 等待 d，期间可被 ctx 取消；返回 false 表示 ctx 已结束。
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// resourceLimitMessage 把排队错误翻译成客户端能正确理解的话。
//
// 关键是抹掉「上游 HTTP 403」这个前缀：它会让下游把排队误读成鉴权失败。
// 原始报文仍然保留在末尾，方便排查。
func resourceLimitMessage(message string) string {
	detail := stripUpstreamPrefix(message)
	hint := "上游模型排队中（code 10605），请稍后重试"
	if wait := retryAfterFrom(message); wait > 0 {
		hint = fmt.Sprintf("上游模型排队中（code 10605），%d 秒后重试", int(wait.Seconds()))
	}
	if detail == "" {
		return hint
	}
	return hint + "：" + truncateRunes(detail, 300)
}

// stripUpstreamPrefix 去掉可能的「上游 HTTP 403: 」前缀（可能叠了多层），
// 以及 upstreamError.Error() 会再补一层的前缀，避免排查时看到
// 「上游 HTTP 403: 上游 HTTP 403: {...}」这种叠字。
func stripUpstreamPrefix(message string) string {
	detail := strings.TrimSpace(message)
	for {
		const prefix = "上游 HTTP "
		if !strings.HasPrefix(detail, prefix) {
			return detail
		}
		rest := detail[len(prefix):]
		idx := strings.Index(rest, ":")
		if idx < 0 {
			return detail
		}
		detail = strings.TrimSpace(rest[idx+1:])
	}
}

// clientError 把内部错误翻译成对外的（状态码, 说明）。
//
// 两条规则：
//
//  1. 排队 / 容量受限统一回 429 而不是 403。429 在客户端侧的含义是「退避重试」，
//     不会被误判成凭据问题，同时 Retry-After 把上游的等待时间传下去。
//  2. 上游的 401 / 403 一律不原样透传。它们描述的是「本代理挂的账号」的状态，
//     与调用方递过来的 API Key 毫无关系；而 401/403 在 OpenAI、Anthropic 生态里
//     等于「你的凭据不对」，客户端会直接报「API key 无效」，真实原因彻底丢失。
//     这类错误按 502（上游异常）回，原始报文照旧带上，方便排查。
func clientError(err error, fallback int) (int, string) {
	if err == nil {
		return fallback, ""
	}
	msg := err.Error()
	if isResourceLimit(msg) {
		return http.StatusTooManyRequests, resourceLimitMessage(msg)
	}
	status := statusOf(err)
	if status == 0 {
		status = statusFromMessage(msg)
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return http.StatusBadGateway, msg
	case status >= 400 && status < 600:
		return status, msg
	}
	return fallback, msg
}

// errorKind 给 Anthropic 风格的错误挑一个类型名。
func errorKind(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	}
	return "api_error"
}

// streamErrorPayload 在「响应头已经发出」之后把上游错误翻译成客户端能理解的
// （状态码, 说明）。规则与 clientError 一致：排队回 429，上游的 401/403 降级成
// 502，绝不能让自己的账号问题被当成调用方凭据问题。
func streamErrorPayload(status int, message string) (int, string) {
	if isResourceLimit(message) {
		return http.StatusTooManyRequests, resourceLimitMessage(message)
	}
	if status == 0 {
		status = statusFromMessage(message)
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return http.StatusBadGateway, message
	case status >= 400 && status < 600:
		return status, message
	}
	return http.StatusBadGateway, message
}

// writeUpstreamFailure 用一个真实的 HTTP 状态码回绝请求。
func writeUpstreamFailure(w http.ResponseWriter, err error, fallback int, anthropic bool) {
	status, message := clientError(err, fallback)
	if status == http.StatusTooManyRequests {
		// Retry-After 转述上游给的等待时长（不做内部上限裁剪），
		// 让客户端自己决定退避多久。
		wait := retryAfterFrom(err.Error())
		if wait <= 0 {
			wait = retryWait(err.Error())
		}
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())))
	}
	if anthropic {
		anthropicError(w, status, errorKind(status), message)
		return
	}
	openAIError(w, status, "upstream_error", message)
}

// upstreamEventError 把流内 error 事件转成 error。
//
// 事件里的文本通常已经带了「上游 HTTP 403: 」前缀，而 upstreamError.Error()
// 还会再加一层，所以这里先剥掉，免得日志里出现叠字。
func upstreamEventError(status int, message string) error {
	if status <= 0 {
		status = statusFromMessage(message)
	}
	return &upstreamError{Status: status, Message: stripUpstreamPrefix(message)}
}

// peekStream 预读上游流的第一个事件。
//
// 上游经常先发一条 error 事件表示「这次请求根本没成」。如果直接开流，网关
// 已经写过 200 头，只能把错误塞进 SSE 里，客户端会以为拿到了一个成功响应
// （非流式请求更是直接变成 HTTP 200 + finish_reason:"error" 的假成功）。
// 把首事件提前取出来，就能用真实状态码回绝：
//
//   - 首事件是 error：返回 error，由调用方决定状态码；
//   - 首事件正常：返回「先补发首事件、再转发原流」的新流；
//   - 等超时或流为空：退回原流，不改变流式语义。
func peekStream(ctx context.Context, ch <-chan chatEvent, wait time.Duration) (<-chan chatEvent, error) {
	if ch == nil {
		return nil, nil
	}
	if wait <= 0 {
		wait = firstEventTimeout
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case ev, ok := <-ch:
		if !ok {
			return ch, nil
		}
		if ev.Type == "error" {
			return nil, upstreamEventError(ev.Status, ev.Error)
		}
		out := make(chan chatEvent, 8)
		go func() {
			defer close(out)
			out <- ev
			for next := range ch {
				out <- next
			}
		}()
		return out, nil
	case <-ctx.Done():
		return ch, nil
	case <-timer.C:
		return ch, nil
	}
}
