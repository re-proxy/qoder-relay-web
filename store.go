package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Plan 是账号订阅套餐快照。
type Plan struct {
	UserType     string `json:"user_type"`
	PlanTierName string `json:"plan_tier_name"`
	EndDate      int64  `json:"end_date,omitempty"`
}

// Quota 是账号额度快照（percentage 语义为「已用比例」）。
type Quota struct {
	Total           *float64 `json:"total,omitempty"`
	Used            *float64 `json:"used,omitempty"`
	Remaining       *float64 `json:"remaining,omitempty"`
	Percentage      *float64 `json:"percentage,omitempty"`
	Unit            string   `json:"unit,omitempty"`
	IsQuotaExceeded bool     `json:"is_quota_exceeded,omitempty"`
	ExpiresAt       int64    `json:"expires_at,omitempty"`
}

// Account 是一个 Qoder 账号（含登录态，整体加密落盘）。
type Account struct {
	ID        string `json:"id"`
	Edition   string `json:"edition"`
	Label     string `json:"label,omitempty"`
	Name      string `json:"name"`
	Email     string `json:"email,omitempty"`
	Phone     string `json:"phone,omitempty"`
	AvatarURL string `json:"avatar_url,omitempty"`
	UID       string `json:"uid"`
	AID       string `json:"aid,omitempty"`
	YxUID     string `json:"yx_uid,omitempty"`
	OrgID     string `json:"org_id,omitempty"`
	OrgName   string `json:"org_name,omitempty"`
	UserType  string `json:"user_type"`
	Group     string `json:"group,omitempty"`

	// 登录态。SecurityToken 对应 Qoder 的 security_oauth_token，PAT 为个人令牌。
	SecurityToken        string `json:"security_token,omitempty"`
	RefreshToken         string `json:"refresh_token,omitempty"`
	PAT                  string `json:"pat,omitempty"`
	TokenExpireAt        int64  `json:"token_expire_at,omitempty"`
	RefreshTokenExpireAt int64  `json:"refresh_token_expire_at,omitempty"`
	AuthSource           string `json:"auth_source,omitempty"`

	// 机器身份（Cosy 头）。
	MachineID    string `json:"machine_id,omitempty"`
	MachineToken string `json:"machine_token,omitempty"`
	MachineType  string `json:"machine_type,omitempty"`

	Plan  *Plan  `json:"plan,omitempty"`
	Quota *Quota `json:"quota,omitempty"`
	// QuotaCheckedAt 是最近一次成功拉取额度的时刻。
	QuotaCheckedAt int64 `json:"quota_checked_at,omitempty"`
	// QuotaExhaustedAt 非 0 表示额度已用尽，账号停止接取请求（0 表示未耗尽）。
	QuotaExhaustedAt int64 `json:"quota_exhausted_at,omitempty"`
	// QuotaResetAt 是预计额度恢复的时刻；0 表示未知，需等额度复查或手动恢复。
	QuotaResetAt int64 `json:"quota_reset_at,omitempty"`

	Status     string `json:"status"` // active | needs_relogin | disabled
	LastError  string `json:"last_error,omitempty"`
	LastUsedAt int64  `json:"last_used_at,omitempty"`
	CreatedAt  int64  `json:"created_at"`
	UpdatedAt  int64  `json:"updated_at"`

	// 签到状态（持久化，跨进程重启保留）
	CheckinDay    string `json:"checkin_day,omitempty"`
	CheckinResult int    `json:"checkin_result,omitempty"`
	CheckinAt     int64  `json:"checkin_retry_at,omitempty"`
	CheckinOff    bool   `json:"checkin_off,omitempty"`

	// 运行期字段，不落盘
	coolUntil int64
}

// APIKey 是一个对外暴露的网关密钥。
type APIKey struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Secret  string `json:"secret"`
	Enabled bool   `json:"enabled"`
	Created int64  `json:"created"`
	// LastUsedAt 记录最近一次成功调用时间，用于管理页展示。
	LastUsedAt int64 `json:"last_used_at,omitempty"`
	Calls      int64 `json:"calls,omitempty"`
}

// ModelSetting 是模型目录的管理覆盖项。
type ModelSetting struct {
	Disabled bool   `json:"disabled,omitempty"`
	Alias    string `json:"alias,omitempty"`
	// Note 记录自定义说明，管理页展示用。
	Note string `json:"note,omitempty"`
}

// Usage 是一条调用记录。
type Usage struct {
	Time       int64  `json:"time"`
	Model      string `json:"model"`
	Account    string `json:"account"`
	AccountID  string `json:"account_id"`
	Edition    string `json:"edition"`
	KeyName    string `json:"key_name,omitempty"`
	Input      int64  `json:"input_tokens"`
	Output     int64  `json:"output_tokens"`
	CacheRead  int64  `json:"cache_read_tokens,omitempty"`
	Success    bool   `json:"success"`
	Status     int    `json:"status"`
	DurationMS int64  `json:"duration_ms"`
	Error      string `json:"error,omitempty"`
}

// State 是整体加密落盘的网关状态。
type State struct {
	// Schema 用于给新增字段做一次性默认值迁移。
	Schema   int                     `json:"schema,omitempty"`
	Accounts []Account               `json:"accounts"`
	Keys     []APIKey                `json:"keys"`
	Models   map[string]ModelSetting `json:"models"`
	Usage    []Usage                 `json:"usage"`
	// CheckinLog 保存最近的签到结果，供管理页展示。
	CheckinLog []CheckinLogEntry `json:"checkin_log,omitempty"`
	// Proxy 保存反代监听配置。
	Proxy ProxyConfig `json:"proxy"`
	// Routing 保存选号策略，Probe 保存可用性检测配置。
	Routing RoutingConfig `json:"routing"`
	Probe   ProbeSetting  `json:"probe"`
	// Availability 保存最近一轮（账号 × 模型）检测结果。
	Availability []Availability `json:"availability,omitempty"`
}

// stateSchema 是当前状态文件结构版本。
const stateSchema = 1

// ProxyConfig 是内置反向代理的配置。
type ProxyConfig struct {
	Enabled           bool   `json:"enabled"`
	Host              string `json:"host"`
	DomesticPort      int    `json:"domestic_port"`
	InternationalPort int    `json:"international_port"`
}

// 选号模式。
const (
	// modeBalance 是负载均衡：把并发与额度摊到整个账号池。
	modeBalance = "balance"
	// modeDrain 是顺序耗尽：固定用一个账号，额度用尽后再换下一个。
	modeDrain = "drain"
)

// RoutingConfig 是账号池的选号策略。
type RoutingConfig struct {
	Mode string `json:"mode"` // balance | drain
	// QuotaGuard 开启后，额度用尽的账号停止接取请求（顺序耗尽模式恒开启）。
	QuotaGuard bool `json:"quota_guard"`
	// QuotaRefresh 是额度巡检间隔（分钟，0 表示关闭巡检）。
	QuotaRefresh int `json:"quota_refresh_min"`
	// DrainCursor 记录每个档位当前正在耗尽的账号 ID。
	DrainCursor map[string]string `json:"drain_cursor,omitempty"`
}

// ProbeSetting 是逐账号逐模型可用性检测的配置。
type ProbeSetting struct {
	Enabled bool `json:"enabled"`
	// IntervalMin 是自动检测间隔（分钟）。
	IntervalMin int `json:"interval_min"`
	// Models 为空表示使用模型目录（每个档位最多取 probeModelLimit 个）。
	Models []string `json:"models,omitempty"`
	// Concurrency 是单轮检测的并发数。
	Concurrency int `json:"concurrency,omitempty"`
	// Cloud 为真时也检测 PAT / Cloud 后端账号（每次会创建会话，开销较大）。
	Cloud bool `json:"cloud,omitempty"`
}

// Availability 是一条（账号 × 模型）可用性探测结果。
type Availability struct {
	AccountID string `json:"account_id"`
	Model     string `json:"model"`
	OK        bool   `json:"ok"`
	Status    int    `json:"status,omitempty"`
	LatencyMS int64  `json:"latency_ms,omitempty"`
	Error     string `json:"error,omitempty"`
	// Quota 表示这次失败是额度用尽导致。
	Quota bool  `json:"quota_exhausted,omitempty"`
	At    int64 `json:"at"`
}

// CheckinLogEntry 是一条签到记录。
type CheckinLogEntry struct {
	Time    int64   `json:"time"`
	Account string  `json:"account"`
	UID     string  `json:"uid"`
	Edition string  `json:"edition"`
	Success bool    `json:"success"`
	Credits float64 `json:"credits,omitempty"`
	Message string  `json:"message"`
}

// Store 是加密状态存储。
type Store struct {
	mu    sync.Mutex
	state State
	dir   string
	aead  cipher.AEAD
}

const storeAAD = "qoder-relay-web:v1"

// openStore 打开（或初始化）加密状态文件。
func openStore(dir, masterKey string) (*Store, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(masterKey))
	if err != nil || len(raw) != 32 {
		return nil, errors.New("RELAY_MASTER_KEY 必须是 base64 编码的 32 字节密钥")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	s := &Store{dir: dir, aead: aead, state: newState()}
	file := filepath.Join(dir, "state.enc")
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return s, s.saveLocked()
	}
	if err != nil {
		return nil, err
	}
	if len(b) < aead.NonceSize() {
		return nil, errors.New("状态文件已损坏：长度不足")
	}
	plain, err := aead.Open(nil, b[:aead.NonceSize()], b[aead.NonceSize():], []byte(storeAAD))
	if err != nil {
		return nil, errors.New("无法解密状态文件，请检查 RELAY_MASTER_KEY 是否与创建时一致")
	}
	if err := json.Unmarshal(plain, &s.state); err != nil {
		return nil, err
	}
	s.normalizeLocked()
	return s, nil
}

func newState() State {
	return State{
		Schema: stateSchema,
		Keys:   []APIKey{},
		Models: map[string]ModelSetting{},
		Usage:  []Usage{},
		Proxy: ProxyConfig{
			Enabled:           false,
			Host:              "0.0.0.0",
			DomesticPort:      7891,
			InternationalPort: 7892,
		},
		Routing: RoutingConfig{
			Mode:         modeBalance,
			QuotaGuard:   true,
			QuotaRefresh: 15,
			DrainCursor:  map[string]string{},
		},
		Probe: ProbeSetting{
			Enabled:     false,
			IntervalMin: 30,
			Concurrency: 3,
		},
	}
}

// normalizeLocked 修正反序列化后的缺省值。
func (s *Store) normalizeLocked() {
	if s.state.Models == nil {
		s.state.Models = map[string]ModelSetting{}
	}
	if s.state.Keys == nil {
		s.state.Keys = []APIKey{}
	}
	for i := range s.state.Accounts {
		a := &s.state.Accounts[i]
		if a.Edition == "" {
			a.Edition = "domestic"
		}
		if a.Status == "" {
			a.Status = "active"
		}
		if a.UserType == "" {
			a.UserType = "personal_standard"
		}
	}
	if s.state.Proxy.DomesticPort == 0 {
		s.state.Proxy.DomesticPort = 7891
	}
	if s.state.Proxy.InternationalPort == 0 {
		s.state.Proxy.InternationalPort = 7892
	}
	if s.state.Proxy.Host == "" {
		s.state.Proxy.Host = "0.0.0.0"
	}

	// 旧版本状态文件没有选号/检测配置：一次性补默认值，之后保留用户的显式选择。
	if s.state.Schema < stateSchema {
		if s.state.Routing.Mode == "" {
			s.state.Routing.Mode = modeBalance
		}
		if s.state.Routing.QuotaRefresh == 0 {
			s.state.Routing.QuotaRefresh = 15
		}
		if !s.state.Routing.QuotaGuard {
			s.state.Routing.QuotaGuard = true
		}
		if s.state.Probe.IntervalMin == 0 {
			s.state.Probe.IntervalMin = 30
		}
		if s.state.Probe.Concurrency == 0 {
			s.state.Probe.Concurrency = 3
		}
		s.state.Schema = stateSchema
	}
	s.state.Routing = normalizeRouting(s.state.Routing)
	s.state.Probe = normalizeProbe(s.state.Probe)
	if len(s.state.Availability) > maxAvailabilityEntries {
		s.state.Availability = s.state.Availability[len(s.state.Availability)-maxAvailabilityEntries:]
	}
}

// saveLocked 原子写入加密状态。调用方必须已持有 s.mu。
func (s *Store) saveLocked() error {
	b, err := json.Marshal(s.state)
	if err != nil {
		return err
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	sealed := s.aead.Seal(nonce, nonce, b, []byte(storeAAD))
	tmp := filepath.Join(s.dir, "state.tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(sealed); err == nil {
		err = f.Sync()
		if err != nil {
			f.Close()
			return err
		}
	} else {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.dir, "state.enc"))
}

// Save 在持锁状态下持久化。
func (s *Store) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked()
}

/* ---------------- 账号 ---------------- */

// Accounts 返回账号副本（按创建时间倒序）。
func (s *Store) Accounts(edition string) []Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Account, 0, len(s.state.Accounts))
	for _, a := range s.state.Accounts {
		if edition != "" && a.Edition != edition {
			continue
		}
		out = append(out, a)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out
}

// Account 按 ID 取账号。
func (s *Store) Account(id string) (Account, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.state.Accounts {
		if a.ID == id {
			return a, true
		}
	}
	return Account{}, false
}

// AccountByUID 按档位 + UID 取账号。
func (s *Store) AccountByUID(edition, uid string) (Account, bool) {
	if uid == "" {
		return Account{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.state.Accounts {
		if a.Edition == edition && a.UID == uid {
			return a, true
		}
	}
	return Account{}, false
}

// UpsertAccount 写入账号；同档位同 UID 时合并（保留既有登录态与额度快照）。
func (s *Store) UpsertAccount(a Account) (Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.Edition == "" {
		a.Edition = "domestic"
	}
	if a.UserType == "" {
		a.UserType = "personal_standard"
	}
	now := time.Now().UnixMilli()
	if a.CreatedAt == 0 {
		a.CreatedAt = now
	}
	a.UpdatedAt = now
	if a.Status == "" {
		if a.SecurityToken != "" || a.PAT != "" {
			a.Status = "active"
		} else {
			a.Status = "needs_relogin"
		}
	}

	if a.UID != "" {
		for i := range s.state.Accounts {
			cur := &s.state.Accounts[i]
			if cur.Edition != a.Edition || cur.UID != a.UID {
				continue
			}
			// 合并：新值优先，缺省沿用旧值
			a.ID = cur.ID
			a.CreatedAt = cur.CreatedAt
			if a.SecurityToken == "" {
				a.SecurityToken = cur.SecurityToken
			}
			if a.RefreshToken == "" {
				a.RefreshToken = cur.RefreshToken
			}
			if a.PAT == "" {
				a.PAT = cur.PAT
			}
			if a.TokenExpireAt == 0 {
				a.TokenExpireAt = cur.TokenExpireAt
			}
			if a.RefreshTokenExpireAt == 0 {
				a.RefreshTokenExpireAt = cur.RefreshTokenExpireAt
			}
			if a.MachineID == "" {
				a.MachineID = cur.MachineID
			}
			if a.MachineToken == "" {
				a.MachineToken = cur.MachineToken
			}
			if a.MachineType == "" {
				a.MachineType = cur.MachineType
			}
			if a.Label == "" {
				a.Label = cur.Label
			}
			if a.Group == "" {
				a.Group = cur.Group
			}
			if a.Quota == nil {
				a.Quota = cur.Quota
			}
			if a.Plan == nil {
				a.Plan = cur.Plan
			}
			if a.AuthSource == "" {
				a.AuthSource = cur.AuthSource
			}
			if a.SecurityToken != "" || a.PAT != "" {
				a.Status = "active"
				a.LastError = ""
			} else {
				a.Status = "needs_relogin"
				a.LastError = "备份不含登录态，请重新登录"
			}
			a.CheckinDay = cur.CheckinDay
			a.CheckinResult = cur.CheckinResult
			a.CheckinAt = cur.CheckinAt
			a.CheckinOff = cur.CheckinOff
			s.state.Accounts[i] = a
			return a, s.saveLocked()
		}
	}

	if a.ID == "" {
		a.ID = randomID("acc")
	}
	if a.SecurityToken == "" && a.PAT == "" {
		a.Status = "needs_relogin"
		a.LastError = "缺少登录凭证"
	}
	s.state.Accounts = append(s.state.Accounts, a)
	return a, s.saveLocked()
}

// UpdateAccount 对账号应用补丁函数。
func (s *Store) UpdateAccount(id string, fn func(*Account)) (Account, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Accounts {
		if s.state.Accounts[i].ID != id {
			continue
		}
		fn(&s.state.Accounts[i])
		s.state.Accounts[i].UpdatedAt = time.Now().UnixMilli()
		acc := s.state.Accounts[i]
		return acc, true, s.saveLocked()
	}
	return Account{}, false, nil
}

// RemoveAccount 删除账号，并清理它的检测结果与顺序耗尽游标。
func (s *Store) RemoveAccount(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, a := range s.state.Accounts {
		if a.ID == id {
			s.state.Accounts = append(s.state.Accounts[:i], s.state.Accounts[i+1:]...)
			s.dropAvailabilityLocked(id)
			for edition, cursor := range s.state.Routing.DrainCursor {
				if cursor == id {
					delete(s.state.Routing.DrainCursor, edition)
				}
			}
			return true, s.saveLocked()
		}
	}
	return false, nil
}

// dropAvailabilityLocked 删除某账号的可用性结果。调用方必须已持有 s.mu。
func (s *Store) dropAvailabilityLocked(accountID string) {
	kept := s.state.Availability[:0]
	for _, r := range s.state.Availability {
		if r.AccountID != accountID {
			kept = append(kept, r)
		}
	}
	s.state.Availability = kept
}

// Counts 返回各档位账号数量统计。
func (s *Store) Counts() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int{"domestic": 0, "international": 0, "proxy_domestic": 0, "proxy_international": 0}
	for _, a := range s.state.Accounts {
		out[a.Edition]++
		if a.Group != "desktop" && a.Status != "disabled" && (a.SecurityToken != "" || a.PAT != "") {
			if a.Edition == "international" {
				out["proxy_international"]++
			} else {
				out["proxy_domestic"]++
			}
		}
	}
	return out
}

/* ---------------- 密钥 ---------------- */

// Keys 返回全部 API Key。
func (s *Store) Keys() []APIKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]APIKey{}, s.state.Keys...)
}

// AddKey 新建一个密钥。
func (s *Store) AddKey(name string) (APIKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(name) == "" {
		name = "新密钥"
	}
	k := APIKey{
		ID:      randomID("key"),
		Name:    name,
		Secret:  "sk-" + secret(),
		Enabled: true,
		Created: time.Now().UnixMilli(),
	}
	s.state.Keys = append(s.state.Keys, k)
	return k, s.saveLocked()
}

// UpdateKey 修改密钥名称 / 启停状态。
func (s *Store) UpdateKey(id string, name *string, enabled *bool) (APIKey, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Keys {
		if s.state.Keys[i].ID != id {
			continue
		}
		if name != nil && strings.TrimSpace(*name) != "" {
			s.state.Keys[i].Name = strings.TrimSpace(*name)
		}
		if enabled != nil {
			s.state.Keys[i].Enabled = *enabled
		}
		k := s.state.Keys[i]
		return k, true, s.saveLocked()
	}
	return APIKey{}, false, nil
}

// RemoveKey 删除密钥。
func (s *Store) RemoveKey(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, k := range s.state.Keys {
		if k.ID == id {
			s.state.Keys = append(s.state.Keys[:i], s.state.Keys[i+1:]...)
			return true, s.saveLocked()
		}
	}
	return false, nil
}

// AuthorizeKey 校验网关密钥并返回其名称。空密钥集时返回拒绝。
func (s *Store) AuthorizeKey(key string) (string, bool) {
	if key == "" {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Keys {
		k := &s.state.Keys[i]
		if k.Enabled && subtleEqual(k.Secret, key) {
			k.LastUsedAt = time.Now().UnixMilli()
			k.Calls++
			return k.Name, true
		}
	}
	return "", false
}

/* ---------------- 模型设置 ---------------- */

// Models 返回模型设置副本。
func (s *Store) Models() map[string]ModelSetting {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]ModelSetting, len(s.state.Models))
	for k, v := range s.state.Models {
		out[k] = v
	}
	return out
}

// SetModel 写入单个模型设置。
func (s *Store) SetModel(id string, setting ModelSetting) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if setting == (ModelSetting{}) {
		delete(s.state.Models, id)
	} else {
		s.state.Models[id] = setting
	}
	return s.saveLocked()
}

/* ---------------- 用量 ---------------- */

const maxUsageEntries = 2000

// Record 追加一条用量记录（自动裁剪到上限），并顺带更新账号最近使用时间。
func (s *Store) Record(u Usage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if u.Time == 0 {
		u.Time = time.Now().UnixMilli()
	}
	s.state.Usage = append(s.state.Usage, u)
	if len(s.state.Usage) > maxUsageEntries {
		s.state.Usage = s.state.Usage[len(s.state.Usage)-maxUsageEntries:]
	}
	if u.AccountID != "" {
		for i := range s.state.Accounts {
			if s.state.Accounts[i].ID == u.AccountID {
				s.state.Accounts[i].LastUsedAt = u.Time
				break
			}
		}
	}
	_ = s.saveLocked()
}

// Usage 返回最近 n 条用量记录（n<=0 表示全部）。
func (s *Store) Usage(n int) []Usage {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := s.state.Usage
	if n > 0 && len(all) > n {
		all = all[len(all)-n:]
	}
	out := append([]Usage{}, all...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time > out[j].Time })
	return out
}

// ClearUsage 清空用量记录。
func (s *Store) ClearUsage() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Usage = []Usage{}
	return s.saveLocked()
}

/* ---------------- 签到日志 ---------------- */

const maxCheckinLog = 300

// AppendCheckin 追加签到日志。
func (s *Store) AppendCheckin(e CheckinLogEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.Time == 0 {
		e.Time = time.Now().UnixMilli()
	}
	s.state.CheckinLog = append(s.state.CheckinLog, e)
	if len(s.state.CheckinLog) > maxCheckinLog {
		s.state.CheckinLog = s.state.CheckinLog[len(s.state.CheckinLog)-maxCheckinLog:]
	}
	_ = s.saveLocked()
}

// CheckinLog 返回签到日志（新→旧）。
func (s *Store) CheckinLog(n int) []CheckinLogEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := s.state.CheckinLog
	if n > 0 && len(all) > n {
		all = all[len(all)-n:]
	}
	out := append([]CheckinLogEntry{}, all...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time > out[j].Time })
	return out
}

/* ---------------- 反代配置 ---------------- */

// ProxyConfig 返回反代配置。
func (s *Store) ProxyConfig() ProxyConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.Proxy
}

// SetProxyConfig 覆盖反代配置。
func (s *Store) SetProxyConfig(p ProxyConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.DomesticPort == 0 {
		p.DomesticPort = 7891
	}
	if p.InternationalPort == 0 {
		p.InternationalPort = 7892
	}
	if p.Host == "" {
		p.Host = "0.0.0.0"
	}
	s.state.Proxy = p
	return s.saveLocked()
}

/* ---------------- 选号策略 / 可用性检测 ---------------- */

// maxAvailabilityEntries 是可用性结果的上限（账号数 × 模型数通常远小于此）。
const maxAvailabilityEntries = 600

// normalizeRouting 收敛选号配置的取值。
func normalizeRouting(cfg RoutingConfig) RoutingConfig {
	if cfg.Mode != modeDrain {
		cfg.Mode = modeBalance
	}
	if cfg.QuotaRefresh < 0 {
		cfg.QuotaRefresh = 0
	}
	if cfg.QuotaRefresh > 1440 {
		cfg.QuotaRefresh = 1440
	}
	if cfg.DrainCursor == nil {
		cfg.DrainCursor = map[string]string{}
	}
	return cfg
}

// normalizeProbe 收敛检测配置的取值。
func normalizeProbe(p ProbeSetting) ProbeSetting {
	if p.IntervalMin <= 0 {
		p.IntervalMin = defaultProbeIntervalMin
	}
	if p.IntervalMin < probeMinIntervalMin {
		p.IntervalMin = probeMinIntervalMin
	}
	if p.IntervalMin > 1440 {
		p.IntervalMin = 1440
	}
	if p.Concurrency <= 0 {
		p.Concurrency = 3
	}
	if p.Concurrency > maxProbeConcurrency {
		p.Concurrency = maxProbeConcurrency
	}
	models := make([]string, 0, len(p.Models))
	seen := map[string]bool{}
	for _, m := range p.Models {
		m = strings.TrimSpace(m)
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		models = append(models, m)
	}
	p.Models = models
	if len(p.Models) == 0 {
		p.Models = nil
	}
	return p
}

// Routing 返回选号配置副本。
func (s *Store) Routing() RoutingConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.state.Routing
	cfg.DrainCursor = map[string]string{}
	for k, v := range s.state.Routing.DrainCursor {
		cfg.DrainCursor[k] = v
	}
	return cfg
}

// SetRouting 覆盖选号配置。
func (s *Store) SetRouting(cfg RoutingConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Routing = normalizeRouting(cfg)
	return s.saveLocked()
}

// ProbeSetting 返回可用性检测配置副本。
func (s *Store) ProbeSetting() ProbeSetting {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.state.Probe
	p.Models = append([]string{}, s.state.Probe.Models...)
	return p
}

// SetProbeSetting 覆盖可用性检测配置。
func (s *Store) SetProbeSetting(p ProbeSetting) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Probe = normalizeProbe(p)
	return s.saveLocked()
}

// Availability 返回全部可用性探测结果（按账号、模型排序）。
func (s *Store) Availability() []Availability {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := append([]Availability{}, s.state.Availability...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].AccountID != out[j].AccountID {
			return out[i].AccountID < out[j].AccountID
		}
		return out[i].Model < out[j].Model
	})
	return out
}

// RecordAvailability 写入一批探测结果：同一（账号 × 模型）只保留最新一条。
func (s *Store) RecordAvailability(list []Availability) error {
	if len(list) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	existing := map[string]int{}
	for i, r := range s.state.Availability {
		existing[r.AccountID+"\x00"+r.Model] = i
	}
	for _, r := range list {
		key := r.AccountID + "\x00" + r.Model
		if i, ok := existing[key]; ok {
			s.state.Availability[i] = r
			continue
		}
		existing[key] = len(s.state.Availability)
		s.state.Availability = append(s.state.Availability, r)
	}
	if len(s.state.Availability) > maxAvailabilityEntries {
		s.state.Availability = s.state.Availability[len(s.state.Availability)-maxAvailabilityEntries:]
	}
	return s.saveLocked()
}

// setDrainCursor 记录某档位当前正在耗尽的账号。
func (s *Store) setDrainCursor(edition, accountID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Routing.DrainCursor == nil {
		s.state.Routing.DrainCursor = map[string]string{}
	}
	if s.state.Routing.DrainCursor[edition] == accountID {
		return
	}
	s.state.Routing.DrainCursor[edition] = accountID
	_ = s.saveLocked()
}

// MarkQuotaExhausted 标记账号额度用尽，使其停止接取请求。
// resetAt 是预计恢复时刻（0 表示未知，等额度复查或手动恢复）。
func (s *Store) MarkQuotaExhausted(id string, resetAt int64, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UnixMilli()
	for i := range s.state.Accounts {
		a := &s.state.Accounts[i]
		if a.ID != id {
			continue
		}
		if a.QuotaExhaustedAt == 0 {
			a.QuotaExhaustedAt = now
		}
		a.QuotaResetAt = resetAt
		if message != "" {
			a.LastError = truncateRunes("额度用尽："+message, 200)
		} else {
			a.LastError = "额度用尽"
		}
		a.UpdatedAt = now
		_ = s.saveLocked()
		return
	}
}

// ClearQuotaExhausted 清除额度用尽标记，让账号重新接取请求。
func (s *Store) ClearQuotaExhausted(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Accounts {
		a := &s.state.Accounts[i]
		if a.ID != id {
			continue
		}
		if a.QuotaExhaustedAt == 0 && a.QuotaResetAt == 0 {
			return
		}
		a.QuotaExhaustedAt = 0
		a.QuotaResetAt = 0
		a.UpdatedAt = time.Now().UnixMilli()
		_ = s.saveLocked()
		return
	}
}

/* ---------------- 账号选择（策略见 router.go） ---------------- */

const (
	cooldownMS     = 120 * 1000
	authCooldownMS = 10 * 60 * 1000
)

// MarkSuccess 清理失败标记与冷却。
func (s *Store) MarkSuccess(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Accounts {
		a := &s.state.Accounts[i]
		if a.ID != id {
			continue
		}
		changed := a.LastError != "" || a.Status == "needs_relogin"
		a.coolUntil = 0
		if changed {
			a.LastError = ""
			if a.Status != "disabled" {
				a.Status = "active"
			}
			a.UpdatedAt = time.Now().UnixMilli()
			_ = s.saveLocked()
		}
		return
	}
}

// MarkFailure 标记失败并进入冷却。401/403 升级为更长冷却并可能标记需重新登录。
func (s *Store) MarkFailure(id string, status int, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cooldown := int64(cooldownMS)
	if status == 401 || status == 403 {
		cooldown = authCooldownMS
	}
	now := time.Now().UnixMilli()
	for i := range s.state.Accounts {
		a := &s.state.Accounts[i]
		if a.ID != id {
			continue
		}
		a.coolUntil = now + cooldown
		code := "?"
		if status > 0 {
			code = fmt.Sprint(status)
		}
		a.LastError = "HTTP " + code + ": " + truncateRunes(message, 200)
		a.UpdatedAt = now
		if (status == 401 || status == 403) && a.RefreshToken == "" && a.PAT == "" {
			a.Status = "needs_relogin"
		}
		_ = s.saveLocked()
		return
	}
}

// SetCheckinState 记录账号的签到结果。
func (s *Store) SetCheckinState(id, day string, result int, retryAt int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Accounts {
		a := &s.state.Accounts[i]
		if a.ID != id {
			continue
		}
		a.CheckinDay = day
		a.CheckinResult = result
		a.CheckinAt = retryAt
		_ = s.saveLocked()
		return
	}
}

// SetCheckinOff 开关某账号的自动签到。
func (s *Store) SetCheckinOff(id string, off bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Accounts {
		if s.state.Accounts[i].ID == id {
			s.state.Accounts[i].CheckinOff = off
			return true, s.saveLocked()
		}
	}
	return false, nil
}

// HasAnyKey 报告是否已配置至少一个启用中的密钥。
func (s *Store) HasAnyKey() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.state.Keys {
		if k.Enabled {
			return true
		}
	}
	return false
}

// subtleEqual 做恒定时间比较，避免密钥逐字节泄露。
func subtleEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var v byte
	for i := 0; i < len(a); i++ {
		v |= a[i] ^ b[i]
	}
	return v == 0
}
