package main

import (
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

/*
选号策略（账号池路由）。

两种模式：

  - balance（负载均衡）：把请求摊到整个账号池。先按进行中的请求数分层，同层里优先额度
    剩余比例高的账号，再按「最近最少使用」与轮转均摊。
  - drain（顺序耗尽）：固定使用一个账号，直到它的额度用尽（或不可用）才切到下一个，依次
    类推。游标持久化，进程重启后从原账号继续。

两条模式共用的底线：

  - 额度用尽的账号不再接取请求：顺序耗尽模式恒开启，负载均衡模式由 quota_guard 控制。
  - 逐模型检测结果参与选号：已知该模型可用的账号优先，其次未检测，最后已知不可用；全都
    不可用时仍返回候选，避免整池停摆（让上游给出真实错误）。
*/

const (
	// availabilityFreshMS 是可用性结果的保鲜期，过期结果不再影响选号。
	availabilityFreshMS = int64(3 * 60 * 60 * 1000)

	// probeMinIntervalMin / defaultProbeIntervalMin / maxProbeConcurrency 收敛检测配置。
	probeMinIntervalMin     = 5
	defaultProbeIntervalMin = 30
	maxProbeConcurrency     = 8

	// 选号时对（账号 × 模型）的三档评价。
	availabilityBad     = 0
	availabilityUnknown = 1
	availabilityOK      = 2
)

// PickOptions 是一次选号的约束。
type PickOptions struct {
	// ForProxy 为真时跳过「桌面端」分组的账号（反代场景）。
	ForProxy bool
	// Model 是本次请求的模型名（会归一化成上游 key 后查检测结果）；为空表示不看模型维度。
	Model string
	// Exclude 是本次请求已经试过、不应再选的账号。
	Exclude map[string]bool
	// Load 返回账号当前进行中的请求数；为 nil 时按 0 计算。
	Load func(accountID string) int
	// NoPersist 让本次选号不写入顺序耗尽游标（仅查询模型目录等旁路场景）。
	NoPersist bool
}

// roundRobin 记录负载均衡模式的轮转位置。
var roundRobin = struct {
	sync.Mutex
	next map[string]int
}{next: map[string]int{}}

// PickAccount 在档位内按当前策略选一个可用账号。
func (s *Store) PickAccount(edition string, opts PickOptions) (Account, bool) {
	now := time.Now().UnixMilli()

	s.mu.Lock()
	drain := s.state.Routing.Mode == modeDrain
	guard := s.state.Routing.QuotaGuard || drain
	cursor := s.state.Routing.DrainCursor[edition]
	var cursorCreatedAt int64
	var hasCursor bool
	for i := range s.state.Accounts {
		a := &s.state.Accounts[i]
		// 到了预计恢复时间就自动解除额度用尽标记。
		if a.QuotaExhaustedAt > 0 && a.QuotaResetAt > 0 && now >= a.QuotaResetAt {
			a.QuotaExhaustedAt = 0
			a.QuotaResetAt = 0
		}
		if a.Edition == edition && a.ID == cursor {
			cursorCreatedAt, hasCursor = a.CreatedAt, true
		}
	}
	candidates := make([]Account, 0, len(s.state.Accounts))
	for _, a := range s.state.Accounts {
		if a.Edition != edition || !accountUsable(a, opts.ForProxy, guard, now) {
			continue
		}
		if opts.Exclude[a.ID] {
			continue
		}
		candidates = append(candidates, a)
	}
	availability := make(map[string]Availability, len(s.state.Availability))
	for _, r := range s.state.Availability {
		availability[r.AccountID+"\x00"+r.Model] = r
	}
	s.mu.Unlock()

	if len(candidates) == 0 {
		return Account{}, false
	}

	// 过期且无续期手段的账号先排除；全都过期时仍保留候选，让上游给出明确错误。
	usable := make([]Account, 0, len(candidates))
	for _, a := range candidates {
		if a.TokenExpireAt == 0 || a.TokenExpireAt > now || a.RefreshToken != "" || a.PAT != "" {
			usable = append(usable, a)
		}
	}
	if len(usable) == 0 {
		usable = candidates
	}

	if drain {
		return s.pickDrain(edition, usable, cursor, cursorCreatedAt, hasCursor, !opts.NoPersist)
	}
	return pickBalanced(edition, usable, opts, availability, now), true
}

// pickDrain 顺序耗尽模式：留在游标账号上，直到它不可用再顺延到下一个。
func (s *Store) pickDrain(edition string, pool []Account, cursor string, cursorCreatedAt int64, hasCursor bool, persist bool) (Account, bool) {
	order := append([]Account{}, pool...)
	sort.SliceStable(order, func(i, j int) bool {
		if order[i].CreatedAt != order[j].CreatedAt {
			return order[i].CreatedAt < order[j].CreatedAt
		}
		return order[i].ID < order[j].ID
	})

	chosen := order[0]
	for _, a := range order {
		if a.ID == cursor {
			return a, true
		}
	}
	// 游标账号已不可用：接在它后面继续，找不到就绕回队首。
	if hasCursor {
		for _, a := range order {
			if a.CreatedAt > cursorCreatedAt || (a.CreatedAt == cursorCreatedAt && a.ID > cursor) {
				chosen = a
				break
			}
		}
	}
	if persist {
		s.setDrainCursor(edition, chosen.ID)
	}
	return chosen, true
}

// pickBalanced 负载均衡模式：并发最少 → 额度最充足 → 最近最少使用 → 轮转。
func pickBalanced(edition string, pool []Account, opts PickOptions, availability map[string]Availability, now int64) Account {
	// 1. 模型维度：已知可用优先，其次未检测，最后已知不可用。
	if key := canonicalModelName(opts.Model); key != "" {
		best := availabilityBad
		for _, a := range pool {
			if rank := availabilityRank(a.ID, key, availability, now); rank > best {
				best = rank
			}
		}
		if best > availabilityBad {
			filtered := make([]Account, 0, len(pool))
			for _, a := range pool {
				if availabilityRank(a.ID, key, availability, now) >= best {
					filtered = append(filtered, a)
				}
			}
			if len(filtered) > 0 {
				pool = filtered
			}
		}
	}

	// 2. 并发最少的先上。
	loadOf := func(a Account) int {
		if opts.Load == nil {
			return 0
		}
		return opts.Load(a.ID)
	}
	minLoad := loadOf(pool[0])
	for _, a := range pool {
		if l := loadOf(a); l < minLoad {
			minLoad = l
		}
	}
	group := make([]Account, 0, len(pool))
	for _, a := range pool {
		if loadOf(a) == minLoad {
			group = append(group, a)
		}
	}

	// 3. 额度剩余比例高的优先，其次最近最少使用。
	sort.SliceStable(group, func(i, j int) bool {
		si, sj := quotaScore(group[i]), quotaScore(group[j])
		if si != sj {
			return si > sj
		}
		return group[i].LastUsedAt < group[j].LastUsedAt
	})

	top := quotaScore(group[0])
	tier := make([]Account, 0, len(group))
	for _, a := range group {
		if quotaScore(a) == top && a.LastUsedAt == group[0].LastUsedAt {
			tier = append(tier, a)
		}
	}

	// 4. 完全同分的账号之间轮转。
	roundRobin.Lock()
	idx := roundRobin.next[edition]
	chosen := tier[idx%len(tier)]
	roundRobin.next[edition] = (idx + 1) % len(tier)
	roundRobin.Unlock()
	return chosen
}

// accountUsable 判断账号是否可以接取请求。
func accountUsable(a Account, forProxy, guard bool, now int64) bool {
	if a.Status == "disabled" {
		return false
	}
	if a.Status == "needs_relogin" && a.RefreshToken == "" && a.PAT == "" {
		return false
	}
	if a.coolUntil > now {
		return false
	}
	if forProxy && a.Group == "desktop" {
		return false
	}
	if a.SecurityToken == "" && a.PAT == "" {
		return false
	}
	// 额度用尽标记或上一次额度快照仍显示超额，都不再派单。
	if guard && (a.QuotaExhaustedAt > 0 || (a.Quota != nil && a.Quota.IsQuotaExceeded)) {
		return false
	}
	return true
}

// availabilityRank 返回（账号 × 模型）的三档评价。
func availabilityRank(accountID, modelKey string, availability map[string]Availability, now int64) int {
	r, ok := availability[accountID+"\x00"+modelKey]
	if !ok {
		return availabilityUnknown
	}
	if r.At > 0 && now-r.At > availabilityFreshMS {
		return availabilityUnknown
	}
	if r.OK {
		return availabilityOK
	}
	return availabilityBad
}

// quotaScore 返回账号额度剩余比例，用于排序。
func quotaScore(a Account) float64 {
	q := a.Quota
	if q == nil || q.IsQuotaExceeded {
		return 0
	}
	if q.ExpiresAt > 0 && q.ExpiresAt < time.Now().UnixMilli() {
		return 0
	}
	if q.Remaining != nil && q.Total != nil && *q.Total > 0 {
		return *q.Remaining / *q.Total
	}
	return 0
}

// quotaExhausted 判断一次额度查询结果是否表示「可用额度已清零」。
func quotaExhausted(usage QuotaUsage) bool {
	if usage.IsQuotaExceeded {
		return true
	}
	q := usage.Quota
	if q == nil {
		return false
	}
	if q.IsQuotaExceeded {
		return true
	}
	if q.Total != nil && *q.Total > 0 {
		if q.Remaining != nil && *q.Remaining <= 0 {
			return true
		}
		if q.Used != nil && *q.Used >= *q.Total {
			return true
		}
	}
	return false
}

// quotaResetAt 把额度过期（周期结束）时间转成预计恢复时刻。
func quotaResetAt(usage QuotaUsage) int64 {
	if usage.ExpiresAt > time.Now().UnixMilli() {
		return usage.ExpiresAt
	}
	return 0
}

// quotaSignalWords 是上游额度错误常见的措辞。
var quotaSignalWords = []string{
	"quota", "insufficient", "out of credits", "credit balance",
	"额度", "余额", "用尽",
}

// quotaExhaustedSignal 判断一次上游错误是否表示额度用尽。
func quotaExhaustedSignal(status int, message string) bool {
	if status == http.StatusPaymentRequired {
		return true
	}
	lower := strings.ToLower(message)
	for _, word := range quotaSignalWords {
		if strings.Contains(lower, word) {
			return true
		}
	}
	return false
}
