package main

import (
	"bytes"
	"encoding/base64"
	"testing"
	"time"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	s, err := openStore(t.TempDir(), key)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	return s
}

func addTestAccount(t *testing.T, s *Store, name string, createdAt int64) Account {
	t.Helper()
	acc, err := s.UpsertAccount(Account{
		Edition:       "domestic",
		Name:          name,
		UID:           "uid-" + name,
		SecurityToken: "token-" + name,
		Status:        "active",
		CreatedAt:     createdAt,
	})
	if err != nil {
		t.Fatalf("UpsertAccount(%s): %v", name, err)
	}
	return acc
}

func mustPick(t *testing.T, s *Store, opts PickOptions) Account {
	t.Helper()
	acc, ok := s.PickAccount("domestic", opts)
	if !ok {
		t.Fatal("PickAccount 没有返回账号")
	}
	return acc
}

func TestBalanceSpreadsAcrossAccounts(t *testing.T) {
	s := newTestStore(t)
	a := addTestAccount(t, s, "a", 1)
	b := addTestAccount(t, s, "b", 2)
	c := addTestAccount(t, s, "c", 3)

	counts := map[string]int{}
	for i := 0; i < 9; i++ {
		counts[mustPick(t, s, PickOptions{}).ID]++
	}
	for _, acc := range []Account{a, b, c} {
		if counts[acc.ID] != 3 {
			t.Fatalf("账号 %s 被选中 %d 次，期望 3 次（分布 %v）", acc.Name, counts[acc.ID], counts)
		}
	}
}

func TestBalancePrefersIdleAccount(t *testing.T) {
	s := newTestStore(t)
	a := addTestAccount(t, s, "a", 1)
	addTestAccount(t, s, "b", 2)

	load := map[string]int{a.ID: 4}
	got := mustPick(t, s, PickOptions{Load: func(id string) int { return load[id] }})
	if got.ID == a.ID {
		t.Fatal("进行中请求更多的账号不应被优先选中")
	}
}

func TestQuotaGuardSkipsExhaustedAccount(t *testing.T) {
	s := newTestStore(t)
	a := addTestAccount(t, s, "a", 1)
	b := addTestAccount(t, s, "b", 2)
	if err := s.SetRouting(RoutingConfig{Mode: modeBalance, QuotaGuard: true, QuotaRefresh: 15}); err != nil {
		t.Fatalf("SetRouting: %v", err)
	}
	s.MarkQuotaExhausted(a.ID, 0, "quota exceeded")

	for i := 0; i < 4; i++ {
		if got := mustPick(t, s, PickOptions{}); got.ID != b.ID {
			t.Fatalf("额度用尽的账号仍在接单: %s", got.Name)
		}
	}
}

func TestQuotaGuardSkipsQuotaSnapshotExceeded(t *testing.T) {
	s := newTestStore(t)
	a := addTestAccount(t, s, "a", 1)
	b := addTestAccount(t, s, "b", 2)
	if err := s.SetRouting(RoutingConfig{Mode: modeBalance, QuotaGuard: true, QuotaRefresh: 15}); err != nil {
		t.Fatalf("SetRouting: %v", err)
	}
	if _, _, err := s.UpdateAccount(a.ID, func(x *Account) {
		x.Quota = &Quota{IsQuotaExceeded: true}
	}); err != nil {
		t.Fatalf("UpdateAccount: %v", err)
	}
	if got := mustPick(t, s, PickOptions{}); got.ID != b.ID {
		t.Fatalf("额度快照已超额的账号不应接单，实际 %s", got.Name)
	}
}

func TestQuotaResetTimeRestoresAccount(t *testing.T) {
	s := newTestStore(t)
	a := addTestAccount(t, s, "a", 1)
	if err := s.SetRouting(RoutingConfig{Mode: modeBalance, QuotaGuard: true, QuotaRefresh: 15}); err != nil {
		t.Fatalf("SetRouting: %v", err)
	}
	s.MarkQuotaExhausted(a.ID, time.Now().Add(-time.Second).UnixMilli(), "quota exceeded")

	if got := mustPick(t, s, PickOptions{}); got.ID != a.ID {
		t.Fatalf("过了预计恢复时间的账号应重新接单，实际选中 %s", got.Name)
	}
}

func TestDrainStaysThenAdvances(t *testing.T) {
	s := newTestStore(t)
	a := addTestAccount(t, s, "a", 1)
	b := addTestAccount(t, s, "b", 2)
	addTestAccount(t, s, "c", 3)
	if err := s.SetRouting(RoutingConfig{Mode: modeDrain, QuotaGuard: true, QuotaRefresh: 0}); err != nil {
		t.Fatalf("SetRouting: %v", err)
	}

	for i := 0; i < 5; i++ {
		if got := mustPick(t, s, PickOptions{}); got.ID != a.ID {
			t.Fatalf("顺序耗尽模式应固定使用最早账号，实际 %s", got.Name)
		}
	}

	s.MarkQuotaExhausted(a.ID, 0, "quota exceeded")
	for i := 0; i < 3; i++ {
		if got := mustPick(t, s, PickOptions{}); got.ID != b.ID {
			t.Fatalf("额度用尽后应切到下一个账号 b，实际 %s", got.Name)
		}
	}

	// 游标已经推进到 b，重启后仍应留在 b。
	if cursor := s.Routing().DrainCursor["domestic"]; cursor != b.ID {
		t.Fatalf("游标 = %q，期望 %q", cursor, b.ID)
	}
}

func TestDrainNoPersistKeepsCursor(t *testing.T) {
	s := newTestStore(t)
	a := addTestAccount(t, s, "a", 1)
	addTestAccount(t, s, "b", 2)
	if err := s.SetRouting(RoutingConfig{Mode: modeDrain, QuotaGuard: true}); err != nil {
		t.Fatalf("SetRouting: %v", err)
	}
	if got := mustPick(t, s, PickOptions{NoPersist: true}); got.ID != a.ID {
		t.Fatalf("应返回最早账号 a，实际 %s", got.Name)
	}
	if cursor := s.Routing().DrainCursor["domestic"]; cursor != "" {
		t.Fatalf("NoPersist 选号不应写游标，实际 %q", cursor)
	}
}

func TestDrainAdvancesPastExcludedAccount(t *testing.T) {
	s := newTestStore(t)
	a := addTestAccount(t, s, "a", 1)
	b := addTestAccount(t, s, "b", 2)
	if err := s.SetRouting(RoutingConfig{Mode: modeDrain, QuotaGuard: true}); err != nil {
		t.Fatalf("SetRouting: %v", err)
	}
	if got := mustPick(t, s, PickOptions{}); got.ID != a.ID {
		t.Fatalf("首个账号应为 a，实际 %s", got.Name)
	}
	got := mustPick(t, s, PickOptions{Exclude: map[string]bool{a.ID: true}})
	if got.ID != b.ID {
		t.Fatalf("a 被排除后应顺延到 b，实际 %s", got.Name)
	}
}

func TestDrainWrapsAroundWhenCursorIsLast(t *testing.T) {
	s := newTestStore(t)
	a := addTestAccount(t, s, "a", 1)
	addTestAccount(t, s, "b", 2)
	c := addTestAccount(t, s, "c", 3)
	if err := s.SetRouting(RoutingConfig{Mode: modeDrain, QuotaGuard: true}); err != nil {
		t.Fatalf("SetRouting: %v", err)
	}
	// 直接把游标设到最后一个账号，并用排除模拟它已失效。
	cfg := s.Routing()
	cfg.DrainCursor["domestic"] = c.ID
	if err := s.SetRouting(cfg); err != nil {
		t.Fatalf("SetRouting: %v", err)
	}
	got := mustPick(t, s, PickOptions{Exclude: map[string]bool{c.ID: true}})
	if got.ID != a.ID {
		t.Fatalf("游标在队尾时应绕回首个账号 a，实际 %s", got.Name)
	}
}

func TestModelAvailabilityInfluencesBalance(t *testing.T) {
	s := newTestStore(t)
	a := addTestAccount(t, s, "a", 1)
	b := addTestAccount(t, s, "b", 2)
	now := time.Now().UnixMilli()

	if err := s.RecordAvailability([]Availability{
		{AccountID: a.ID, Model: "dfmodel", OK: false, Error: "模型不可用", At: now},
		{AccountID: b.ID, Model: "dfmodel", OK: true, At: now},
	}); err != nil {
		t.Fatalf("RecordAvailability: %v", err)
	}

	for i := 0; i < 4; i++ {
		// 模型名大小写不同也应命中同一条检测结果。
		got := mustPick(t, s, PickOptions{Model: " DFModel "})
		if got.ID != b.ID {
			t.Fatalf("应选择该模型可用的账号 b，实际 %s", got.Name)
		}
	}
}

func TestStaleAvailabilityIgnored(t *testing.T) {
	s := newTestStore(t)
	a := addTestAccount(t, s, "a", 1)
	b := addTestAccount(t, s, "b", 2)
	old := time.Now().Add(-4 * time.Hour).UnixMilli()

	if err := s.RecordAvailability([]Availability{
		{AccountID: a.ID, Model: "dfmodel", OK: false, At: old},
		{AccountID: b.ID, Model: "dfmodel", OK: true, At: old},
	}); err != nil {
		t.Fatalf("RecordAvailability: %v", err)
	}

	seen := map[string]bool{}
	for i := 0; i < 4; i++ {
		seen[mustPick(t, s, PickOptions{Model: "dfmodel"}).ID] = true
	}
	if !seen[a.ID] {
		t.Fatal("过期的检测结果不应继续排除账号")
	}
}

func TestCanonicalModelName(t *testing.T) {
	cases := map[string]string{
		"":               "auto",
		"  DFModel ":     "dfmodel",
		"Qwen3.8-Max":    "qwen3.8-max",
		"deepseek-flash": "deepseek-flash",
	}
	for in, want := range cases {
		if got := canonicalModelName(in); got != want {
			t.Errorf("canonicalModelName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestProbeModelTasksSkipsCloudAndDisabled(t *testing.T) {
	s := newTestStore(t)
	legacy := addTestAccount(t, s, "legacy", 1)
	cloud, err := s.UpsertAccount(Account{
		Edition: "domestic", Name: "cloud", UID: "uid-cloud", PAT: "pat-cloud",
		Status: "active", CreatedAt: 2,
	})
	if err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}
	disabled, err := s.UpsertAccount(Account{
		Edition: "international", Name: "off", UID: "uid-off", SecurityToken: "t",
		Status: "disabled", CreatedAt: 3,
	})
	if err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}
	app := &App{store: s}
	tasks := app.probeModelTasks("dfmodel")
	if len(tasks) != 1 || tasks[0].account.ID != legacy.ID {
		t.Fatalf("模型级检测应只覆盖普通账号，实际 %+v", tasks)
	}
	for _, task := range tasks {
		if task.account.ID == cloud.ID || task.account.ID == disabled.ID {
			t.Fatalf("不应检测 Cloud/停用账号: %s", task.account.Name)
		}
	}
}

func TestStatusFromMessage(t *testing.T) {
	cases := map[string]int{
		"上游 HTTP 429: quota exceeded": 429,
		"HTTP 500: boom":              500,
		"没有状态码":                       0,
	}
	for message, want := range cases {
		if got := statusFromMessage(message); got != want {
			t.Errorf("statusFromMessage(%q) = %d, want %d", message, got, want)
		}
	}
}

func TestQuotaExhaustedSignal(t *testing.T) {
	cases := []struct {
		status  int
		message string
		want    bool
	}{
		{200, "ok", false},
		{402, "payment required", true},
		{429, "quota exceeded", true},
		{429, "rate limit reached", false},
		{400, "context length exceeded", false},
		{500, "insufficient balance", true},
		{429, "账户余额不足", true},
	}
	for _, c := range cases {
		if got := quotaExhaustedSignal(c.status, c.message); got != c.want {
			t.Errorf("quotaExhaustedSignal(%d, %q) = %v, want %v", c.status, c.message, got, c.want)
		}
	}
}

func TestQuotaExhaustedFromUsage(t *testing.T) {
	total := func(v float64) *float64 { return &v }
	cases := []struct {
		name  string
		usage QuotaUsage
		want  bool
	}{
		{"上游标记超额", QuotaUsage{IsQuotaExceeded: true}, true},
		{"剩余为零", QuotaUsage{Quota: &Quota{Total: total(100), Remaining: total(0)}}, true},
		{"已用满", QuotaUsage{Quota: &Quota{Total: total(100), Used: total(100)}}, true},
		{"仍有剩余", QuotaUsage{Quota: &Quota{Total: total(100), Used: total(40), Remaining: total(60)}}, false},
		{"没有额度信息", QuotaUsage{}, false},
	}
	for _, c := range cases {
		if got := quotaExhausted(c.usage); got != c.want {
			t.Errorf("%s: quotaExhausted = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestNormalizeRouting(t *testing.T) {
	got := normalizeRouting(RoutingConfig{Mode: "bogus", QuotaRefresh: -5})
	if got.Mode != modeBalance {
		t.Fatalf("mode = %q, want %q", got.Mode, modeBalance)
	}
	if got.QuotaRefresh != 0 {
		t.Fatalf("quota_refresh = %d, want 0", got.QuotaRefresh)
	}
	if got.DrainCursor == nil {
		t.Fatal("DrainCursor 不应为 nil")
	}
}

func TestStateMigrationDefaults(t *testing.T) {
	s := &Store{state: State{}}
	s.normalizeLocked()
	if s.state.Schema != stateSchema {
		t.Fatalf("schema = %d, want %d", s.state.Schema, stateSchema)
	}
	if s.state.Routing.Mode != modeBalance || !s.state.Routing.QuotaGuard || s.state.Routing.QuotaRefresh != 15 {
		t.Fatalf("旧状态迁移结果异常: %+v", s.state.Routing)
	}
}
