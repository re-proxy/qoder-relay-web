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
逐账号逐模型可用性检测（手动检修）+ 额度巡检（自动）。

检测会对被检查的账号真正发一条极小的请求（max_tokens=16 的 "ping"），因此只由管理页
手动触发，不做任何定时扫描：可以在「模型」页按模型检查所有账号，也可以在账号行检查
单个账号。结果按（账号 × 模型）落盘，账号页矩阵与模型页汇总都来自它；3 小时内的结果
还会作为选号的软优先级（已知可用 > 未检测 > 已知不可用），过期后自然失效。

额度巡检与检测不同：它只查额度元数据，不产生推理 token，用于把「可用额度已清零」的
账号及时标记为停止接取请求。
*/

const (
	// probeModelLimit 是单个账号一次检测覆盖的模型数量上限（取模型目录前 N 个）。
	probeModelLimit = 12
	// probeTaskCap 是单次手动检测的任务上限，避免误触发大规模消耗。
	probeTaskCap = 200
	// probeConcurrency 是检测并发数。
	probeConcurrency = 3
	probeTimeout     = 40 * time.Second
	probeMaxTokens   = 16
	// quotaExhaustedPrefix 是额度用尽时写入账号的错误前缀，便于恢复时精确清理。
	quotaExhaustedPrefix = "额度用尽"
)

// probeTask 是一次待执行的（账号 × 模型）检测。
type probeTask struct {
	account Account
	model   string
}

// probeRunning 报告是否有检测正在执行。
func (a *App) probeRunning() bool { return a.probing.Load() }

// probeEligible 判断账号是否值得检测。
func probeEligible(acc Account) bool {
	if acc.Status == "disabled" {
		return false
	}
	return acc.SecurityToken != "" || acc.PAT != ""
}

// catalogModelKeys 返回某档位用于检测的模型 key（模型目录前 probeModelLimit 个）。
func (a *App) catalogModelKeys(ctx context.Context, edition string) []string {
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

// probeAccountTasks 构建「检查这个账号的全部模型」任务。
func (a *App) probeAccountTasks(ctx context.Context, acc Account) []probeTask {
	models := a.catalogModelKeys(ctx, acc.Edition)
	tasks := make([]probeTask, 0, len(models))
	for _, model := range models {
		tasks = append(tasks, probeTask{account: acc, model: model})
	}
	return tasks
}

// probeModelTasks 构建「检查这个模型在所有账号上的表现」任务。
// Cloud/PAT 账号每次请求都会新建会话，模型级批量检测默认跳过；要测单个 PAT 账号请用它自己的「检测」。
func (a *App) probeModelTasks(model string) []probeTask {
	tasks := make([]probeTask, 0, 8)
	for _, edition := range editionList {
		for _, acc := range a.store.Accounts(edition) {
			if !probeEligible(acc) || acc.PAT != "" {
				continue
			}
			tasks = append(tasks, probeTask{account: acc, model: model})
		}
	}
	return tasks
}

// startProbe 在后台执行一批检测；已有检测在跑时返回 false。
func (a *App) startProbe(ctx context.Context, build func() []probeTask) bool {
	if !a.probing.CompareAndSwap(false, true) {
		return false
	}
	go func() {
		defer a.probing.Store(false)
		tasks := build()
		if len(tasks) == 0 {
			logf("可用性检测：没有可检测的账号或模型")
			return
		}
		if len(tasks) > probeTaskCap {
			tasks = tasks[:probeTaskCap]
		}
		a.runProbeTasks(ctx, tasks)
	}()
	return true
}

// runProbeTasks 并发执行检测并落盘结果。
func (a *App) runProbeTasks(ctx context.Context, tasks []probeTask) {
	sem := make(chan struct{}, probeConcurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	results := make([]Availability, 0, len(tasks))

	for _, task := range tasks {
		wg.Add(1)
		sem <- struct{}{}
		go func(task probeTask) {
			defer wg.Done()
			defer func() { <-sem }()
			res := a.probeAccountModel(ctx, task.account, task.model)
			mu.Lock()
			results = append(results, res)
			mu.Unlock()
		}(task)
	}
	wg.Wait()

	if len(results) == 0 {
		return
	}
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
	// 排队 / 容量受限的 403 是个例外：它不是登录态问题，冷却由代理侧退避处理，
	// 这里不能把健康账号标成需要重新登录。
	if status == 401 || (status == 403 && !isResourceLimit(message)) {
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

// startPoolMaintenance 每分钟对齐一次额度巡检；可用性检测不参与调度，只手动触发。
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
}
