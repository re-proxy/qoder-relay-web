package main

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

/*
逐账号逐模型可用性检测 + 额度巡检。

检测：对每个账号、每个模型发一条极小的请求（max_tokens=16 的 "ping"），记录是否可用、
延迟与错误。结果按（账号 × 模型）落盘，既供管理页展示矩阵，也参与选号（见 router.go）。

额度巡检：定期查一次每个账号的额度，把「可用额度已清零」的账号标记为停止接取请求，
额度恢复（下一个计费周期或手动清理）后自动恢复。

两条循环都由 startPoolMaintenance 驱动，间隔取自管理页配置。
*/

const (
	probeModelLimit = 12
	probeTimeout    = 40 * time.Second
	probeMaxTokens  = 16
	// quotaExhaustedPrefix 是额度用尽时写入账号的错误前缀，便于恢复时精确清理。
	quotaExhaustedPrefix = "额度用尽"
)

// probeRunning 报告是否有检测正在执行。
func (a *App) probeRunning() bool { return a.probing.Load() }

// probeModelsFor 决定某个档位这一轮要检测哪些模型。
func (a *App) probeModelsFor(ctx context.Context, edition string, cfg ProbeSetting) []string {
	if len(cfg.Models) > 0 {
		out := append([]string{}, cfg.Models...)
		if len(out) > probeModelLimit {
			out = out[:probeModelLimit]
		}
		return out
	}
	catalog := a.modelCatalog(ctx, edition)
	out := make([]string, 0, probeModelLimit)
	for _, m := range catalog {
		if m.ID == "" {
			continue
		}
		out = append(out, m.ID)
		if len(out) >= probeModelLimit {
			break
		}
	}
	return out
}

// runProbeAll 跑一轮检测（onlyAccountID 非空时只测该账号）。
func (a *App) runProbeAll(ctx context.Context, onlyAccountID string) {
	if !a.probing.CompareAndSwap(false, true) {
		return
	}
	defer a.probing.Store(false)

	cfg := a.store.ProbeSetting()
	sem := make(chan struct{}, cfg.Concurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	results := make([]Availability, 0, 16)

	for _, edition := range editionList {
		models := a.probeModelsFor(ctx, edition, cfg)
		if len(models) == 0 {
			continue
		}
		for _, acc := range a.store.Accounts(edition) {
			if onlyAccountID != "" && acc.ID != onlyAccountID {
				continue
			}
			if acc.Status == "disabled" || (acc.SecurityToken == "" && acc.PAT == "") {
				continue
			}
			// Cloud 后端每次请求都会新建会话，默认不参与自动检测。
			if acc.PAT != "" && !cfg.Cloud {
				continue
			}
			for _, model := range models {
				wg.Add(1)
				sem <- struct{}{}
				go func(acc Account, model string) {
					defer wg.Done()
					defer func() { <-sem }()
					res := a.probeAccountModel(ctx, acc, model)
					mu.Lock()
					results = append(results, res)
					mu.Unlock()
				}(acc, model)
			}
		}
	}
	wg.Wait()

	if len(results) > 0 {
		if err := a.store.RecordAvailability(results); err != nil {
			logf("保存可用性结果失败: %v", err)
		}
		ok := 0
		for _, r := range results {
			if r.OK {
				ok++
			}
		}
		logf("可用性检测完成：%d/%d 可用", ok, len(results))
	}
}

// probeAccountModel 对单个（账号 × 模型）做一次最小请求检测。
func (a *App) probeAccountModel(ctx context.Context, acc Account, model string) Availability {
	started := time.Now()
	model = strings.TrimSpace(model)
	res := Availability{AccountID: acc.ID, Model: canonicalModelName(model)}
	acc = a.freshAccount(ctx, acc)

	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	ch, err := streamChat(pctx, ChatRequest{
		Account:   acc,
		Edition:   editionOf(acc.Edition),
		Model:     model,
		Messages:  []ChatMessage{{Role: "user", Content: "ping"}},
		MaxTokens: probeMaxTokens,
		Timeout:   20 * time.Second,
	})
	if err != nil {
		status := statusOf(err)
		if status == 0 {
			status = statusFromMessage(err.Error())
		}
		return a.finishProbe(res, acc, started, status, err.Error())
	}

	sawOutput := false
	failure := ""
	for ev := range ch {
		switch ev.Type {
		case "content", "reasoning", "tool_calls":
			sawOutput = true
		case "error":
			failure = ev.Error
		}
	}
	if sawOutput && failure == "" {
		res.OK = true
		res.LatencyMS = time.Since(started).Milliseconds()
		res.At = time.Now().UnixMilli()
		return res
	}
	if failure == "" {
		failure = "上游未返回任何内容"
	}
	return a.finishProbe(res, acc, started, statusFromMessage(failure), failure)
}

// finishProbe 记录失败结果，并把账号级的结论写回存储。
func (a *App) finishProbe(res Availability, acc Account, started time.Time, status int, message string) Availability {
	res.OK = false
	res.Status = status
	res.Error = truncateRunes(message, 200)
	res.LatencyMS = time.Since(started).Milliseconds()
	res.At = time.Now().UnixMilli()
	if quotaExhaustedSignal(status, message) {
		res.Quota = true
		a.store.MarkQuotaExhausted(acc.ID, 0, message)
		return res
	}
	// 登录态问题对整账号生效，与模型无关，直接进入冷却。
	if status == 401 || status == 403 {
		a.store.MarkFailure(acc.ID, status, message)
	}
	return res
}

var httpStatusInMessage = regexp.MustCompile(`HTTP (\d{3})`)

// statusFromMessage 从上游错误文本里取出状态码（取不到返回 0）。
func statusFromMessage(message string) int {
	m := httpStatusInMessage.FindStringSubmatch(message)
	if m == nil {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0
	}
	return n
}

/* ---------------- 额度巡检 ---------------- */

// refreshQuota 拉取单个账号额度，并同步「额度用尽」标记。
func (a *App) refreshQuota(ctx context.Context, acc Account) *Quota {
	acc = a.freshAccount(ctx, acc)
	usage, err := GetQuotaUsage(ctx, editionOf(acc.Edition), acc)
	if err != nil {
		logf("额度刷新 %s 失败: %v", accountDisplayName(acc), err)
		return nil
	}
	a.applyQuotaResult(acc.ID, usage)
	return usage.Quota
}

// applyQuotaResult 把一次额度查询结果写回账号，并同步额度用尽标记。
func (a *App) applyQuotaResult(accountID string, usage QuotaUsage) {
	exhausted := quotaExhausted(usage)
	resetAt := quotaResetAt(usage)
	now := time.Now().UnixMilli()
	_, _, _ = a.store.UpdateAccount(accountID, func(x *Account) {
		if usage.Quota != nil {
			x.Quota = usage.Quota
		}
		x.QuotaCheckedAt = now
		if exhausted {
			if x.QuotaExhaustedAt == 0 {
				x.QuotaExhaustedAt = now
			}
			x.QuotaResetAt = resetAt
			x.LastError = quotaExhaustedPrefix
			return
		}
		x.QuotaExhaustedAt = 0
		x.QuotaResetAt = 0
		if strings.HasPrefix(x.LastError, quotaExhaustedPrefix) {
			x.LastError = ""
		}
	})
}

// refreshAllQuotas 巡检全部账号额度。
func (a *App) refreshAllQuotas(ctx context.Context) {
	if !a.quotaRefreshing.CompareAndSwap(false, true) {
		return
	}
	defer a.quotaRefreshing.Store(false)
	for _, edition := range editionList {
		for _, acc := range a.store.Accounts(edition) {
			if acc.Status == "disabled" || (acc.SecurityToken == "" && acc.PAT == "") {
				continue
			}
			if ctx.Err() != nil {
				return
			}
			a.refreshQuota(ctx, acc)
		}
	}
}

/* ---------------- 调度 ---------------- */

// startPoolMaintenance 每分钟对齐一次额度巡检与可用性检测。
func (a *App) startPoolMaintenance(ctx context.Context) {
	go func() {
		timer := time.NewTimer(15 * time.Second)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			a.maintainPool(ctx)
			timer.Reset(time.Minute)
		}
	}()
}

func (a *App) maintainPool(ctx context.Context) {
	now := time.Now()

	routing := a.store.Routing()
	if routing.QuotaRefresh > 0 && now.Sub(a.lastQuotaRefresh) >= time.Duration(routing.QuotaRefresh)*time.Minute {
		a.lastQuotaRefresh = now
		go a.refreshAllQuotas(ctx)
	}

	probe := a.store.ProbeSetting()
	if probe.Enabled && now.Sub(a.lastProbe) >= time.Duration(probe.IntervalMin)*time.Minute {
		a.lastProbe = now
		go a.runProbeAll(ctx, "")
	}
}
