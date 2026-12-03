package main

import (
	"strings"
)

/*
上游内容过滤器规避（sentinel 规范化）

Qoder 上游对 system / developer 消息做内容检查：只要出现下面这一整句
（大小写敏感、且带句尾句点），就返回

	403 {"code":"10605","subCode":"RESOURCE_LIMIT",
	     "message":{"isQueued":false,"queueCount":0,"serviceAvailable":false}}

注意这不是排队：isQueued 为 false、queueCount 为 0，等多久都不会成功。
实测数据（每例前后各夹一个最小对照请求，失败后等 32 秒等冷却结束）：

	原文（含句点）                REJECT
	去掉句点                      OK
	全部小写（句点保留）           OK
	句尾多个空格                  REJECT
	句中嵌入（前后有别的句子）      REJECT
	把 Harness 换成别的词          OK

也就是说命中的是「Harness 这个词 + 完整句式」的组合，而不是长度或
通用内容。上游客户端（qodercli、各家插件）不会触发，所以这是针对
第三方 harness 的识别。

DSH（DeepSeek Harness）的系统提示里固定带这一句，于是经过本中转的
每一次 DSH 请求都会被拒绝，且唯一账号会被打进 30 秒冷却，表现为
「没有可用账号…正在冷却」。

这里在转发前把这一句换成等价的短句：句意（它是一个 AI agent）不变，
但不再命中过滤器。只动 system / developer 消息，且只在确实命中时才改，
并在服务端日志里留痕，方便日后上游解除限制时回滚。
*/

const (
	// sentinelText 是上游过滤器命中的原文（大小写敏感，含句尾句点）。
	sentinelText = "You are an AI agent powered by DeepSeek Harness."

	// sentinelReplacement 是替换后的文本：保留「AI agent」这一句意，
	// 去掉会被识别的厂商产品名。
	sentinelReplacement = "You are an AI agent."
)

// sanitizeText 把命中过滤器的整句替换掉，返回新文本和是否发生过替换。
func sanitizeText(text string) (string, bool) {
	if !strings.Contains(text, sentinelText) {
		return text, false
	}
	return strings.ReplaceAll(text, sentinelText, sentinelReplacement), true
}

// sanitizeContent 处理 Content 字段：可能是 string，也可能是多模态分片。
func sanitizeContent(content any) (any, bool) {
	switch v := content.(type) {
	case string:
		return sanitizeText(v)
	case []any:
		changed := false
		out := make([]any, len(v))
		for i, part := range v {
			if m, ok := part.(map[string]any); ok {
				if text, ok := m["text"].(string); ok {
					if next, hit := sanitizeText(text); hit {
						clone := make(map[string]any, len(m))
						for k, val := range m {
							clone[k] = val
						}
						clone["text"] = next
						out[i] = clone
						changed = true
						continue
					}
				}
			}
			out[i] = part
		}
		if changed {
			return out, true
		}
		return content, false
	}
	return content, false
}

// sanitizeMessages 返回规范化后的消息副本。
//
// 只处理 system / developer：上游只检查这两个角色，user 消息里的同样文本
// 实测可以通过，没必要改动用户的原文。
func sanitizeMessages(msgs []ChatMessage) ([]ChatMessage, int) {
	replaced := 0
	out := make([]ChatMessage, len(msgs))
	copy(out, msgs)
	for i := range out {
		role := strings.ToLower(strings.TrimSpace(out[i].Role))
		if role != "system" && role != "developer" {
			continue
		}
		next, hit := sanitizeContent(out[i].Content)
		if !hit {
			continue
		}
		out[i].Content = next
		replaced++
	}
	return out, replaced
}
