// Package server 暴露 OpenAI 兼容 HTTP 接口，按模型名前缀路由到不同上游。
package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"wild-work/internal/auth"
	"wild-work/internal/config"
	"wild-work/internal/ledger"
	"wild-work/internal/loopguard"
	"wild-work/internal/pool"
	"wild-work/internal/provider"
	"wild-work/internal/upstream"
	// 别名 statsEngine：与运行统计引擎包名一致（本包无同名局部变量，别名仅为与 app 包对齐可读）
	statsEngine "wild-work/internal/stats"
)

// Runtime 是一个平台的一组运行时资源：pool + upstream + 静态模型兜底。
type Runtime struct {
	Kind         provider.Kind
	Pool         *pool.Pool
	Upstream     provider.Upstream
	StaticModels []provider.ModelInfo

	// CountServerErrorAsAccountFault 显式要求「本渠道的上游 5xx 计入账号错误」。
	//
	// 默认 false：5xx 的语义是服务端故障，与客户端凭据健康无关。曾经的默认是「计入」，
	// 实测一次上游 500 风暴会让一个请求轮转 3 个账号各 +1，err_threshold=3 ⇒ 重试一次
	// 就把整池健康账号冷却 10 分钟、整条渠道 503（上游 2026-10-18 lobsterai 事故）。
	// ErrServer 仍可轮换（换号重试的机会保留），只是不再累计 errCount。
	//
	// 仅当某渠道**确实用 5xx 表达账号级封禁/欠费**时才置 true —— 当前无一渠道如此。
	CountServerErrorAsAccountFault bool

	// SingleAccount 声明该渠道只有唯一一个、且**无法人工恢复**的账号（当前仅 oczen 匿名）。
	// 语义：任何账号级惩罚（冷却/计数/禁用）都等价于「整条渠道下线」，故一律不适用——
	// 出错就原文透传，把重试交给客户端。区别于 CountServerErrorAsAccountFault（那只管 5xx 是否计数）。
	// 生效范围：
	//   - 传输层错误：不累计 errCount（否则 3 次网络抖动即冷却唯一账号）；
	//   - ErrSoftRate（429）：不冷却。单账号无号可轮换，冷却只会把后续请求挡在
	//     挑号阶段（返回 no_healthy_account），连「稍后重试」都做不到；透传 429
	//     才能让客户端按 Retry-After 自行重试；
	//   - 其余分类：统一不罚账号（ErrHardCredit 无余额概念、ErrSessionDead 不可重登）。
	SingleAccount bool

	mu       sync.RWMutex
	models   []provider.ModelInfo
	fetched  time.Time
	lastFail time.Time
}

// Config handler 依赖。
type Config struct {
	Runtimes map[provider.Kind]*Runtime
	APIKey   string // 空 = 不鉴权

	// WebUI 为内嵌的静态 Web UI 文件系统（go:embed 产物）；非 nil 时挂载到 /
	WebUI fs.FS
	// AttachAPI 由调用方注册管理 API 路由（internal/app 的 HandleAPI）
	AttachAPI func(mux *http.ServeMux)

	// 兼容旧调用方：只传 Pool/Upstream 时等价于只启用 workbuddy。
	Pool     *pool.Pool
	Upstream provider.Upstream

	// Ledger 用量/积分流水记账器（非 nil 时成功请求记 token 流水）。
	Ledger *ledger.Ledger

	// Stats 运行统计引擎（非 nil 时转发请求插桩 AddUsage/AddRequestRow；见 internal/stats 包注释）。
	Stats *statsEngine.Stats

	HardCooldown time.Duration
	// MaxRequestBody 请求体上限（字节）。0 = 用 DefaultMaxRequestBody（128MiB）。
	MaxRequestBody int64
	// StickyMaxRequests 同渠道粘性账号连续成功使用多少次后轮换。0 = 默认 50。
	StickyMaxRequests int
	// HardCooldownFor 硬冷却时长计算钩子（nil 时恒用 HardCooldown）。装配层注入
	// config.HardCooldownFor（402 截到每日发奖窗口），server 不直接依赖 config。
	HardCooldownFor func(now time.Time) time.Duration
	SoftCooldown    time.Duration
	ErrThreshold    int
	ErrCooldown     time.Duration
	RefreshSkew     time.Duration

	// ModelFallbacks 模型降级链初始值（面板保存后经 SetModelFallbacks 热更新）。
	ModelFallbacks []config.ModelFallbackRule

	// ReasoningEfforts 思考强度注入映射初始值（面板保存后经 SetReasoningEfforts 热更新）。
	ReasoningEfforts map[string]string

	// RepairToolPairing 转发前修补悬空 tool_call 配对（上游断流残留 → 上游整会话拒收
	// 11148，本仓 R173/L27）。这是初始值；面板保存后经 SetRepairToolPairing 热更新。
	RepairToolPairing bool
}

// stickyEntry 粘性路由记录：记录上次路由账号及连续使用次数。
// 不使用 credits（pool 中余额仅在签到/手动刷新时更新，对话后是 stale 数据），
// 改用请求计数：连续请求 maxReqs 次后自动降级换账号。
type stickyEntry struct {
	uid      string
	reqCount int
	maxReqs  int
}

// Handler 主路由。
type Handler struct {
	cfg Config
	mux *http.ServeMux

	ledger *ledger.Ledger     // 记账器（cfg.Ledger 透传，nil = 不记账）
	stats  *statsEngine.Stats // 运行统计引擎（cfg.Stats 透传，nil = 不插桩）

	apiMu    sync.RWMutex // 保护 cfg.APIKey（面板可运行时修改）
	stickyMu sync.RWMutex
	sticky   map[string]*stickyEntry // runtimeKind → stickyEntry

	// 桌宠实时流量计：一次「已选定账号、即将打上游」算一次。
	// 刻意不复用 sticky 的 reqCount（那是粘性路由的每账号计数，不是全局流量），
	// 也不查 ledger（R17 的按需扫描设计不适合秒级轮询）。
	// 与上游新加的 h.stats（运行统计引擎）并存：那是按需聚合口径，这是秒级实时值。
	traffic atomic.Int64
	lastReq atomic.Int64 // Unix 毫秒

	fbMu      sync.RWMutex               // 保护 fallbacks（面板可运行时修改）
	fallbacks []config.ModelFallbackRule // 模型降级链（cfg.ModelFallbacks 初始，热更新经 SetModelFallbacks）
	// aliases 是 fallbacks 的派生索引（别名 → 主力模型全路径），与 fallbacks 同锁同寿命：
	// 任何写入 fallbacks 的地方都必须经 setFallbacks 重建，避免两份状态漂移（R129）。
	aliases map[string]string

	efMu    sync.RWMutex      // 保护 efforts（面板可运行时修改）
	efforts map[string]string // 思考强度注入映射（cfg.ReasoningEfforts 初始，热更新经 SetReasoningEfforts）

	runtimesMu sync.RWMutex               // 保护 customRts 动态热更新（R66）
	customRts  map[provider.Kind]*Runtime // 自定义渠道运行时

	repairMu      sync.RWMutex // 保护 repairPairing（面板可运行时修改）
	repairPairing bool         // 悬空 tool_call 修补开关（cfg 初始，热更新经 SetRepairToolPairing）
}

// SetRepairToolPairing 热更新「悬空 tool_call 修补」开关（面板保存后由 app 层回调）。
// 不重启即生效：下一个请求即按新值；开关只影响转发前的请求体修补，不涉及账号状态。
func (h *Handler) SetRepairToolPairing(on bool) {
	h.repairMu.Lock()
	h.repairPairing = on
	h.repairMu.Unlock()
}

// repairEnabled 读当前修补开关（持锁：面板保存与转发路径并发）。
func (h *Handler) repairEnabled() bool {
	h.repairMu.RLock()
	defer h.repairMu.RUnlock()
	return h.repairPairing
}

// SetCustomRuntimes 热更新自定义渠道运行时（面板保存后由 app 层回调）。
func (h *Handler) SetCustomRuntimes(rts map[provider.Kind]*Runtime) {
	h.runtimesMu.Lock()
	h.customRts = rts
	h.runtimesMu.Unlock()
}

// getRuntime 取渠道运行时。内建渠道优先——自定义渠道名不得与内建同名，
// 该约束由 custom.ChannelConfig.Validate 强制（否则两层会指向不同 Runtime：
// 面板/账号操作打到自定义池，而对话请求走内建渠道）。
func (h *Handler) getRuntime(k provider.Kind) *Runtime {
	if rt := h.cfg.Runtimes[k]; rt != nil {
		return rt
	}
	h.runtimesMu.RLock()
	defer h.runtimesMu.RUnlock()
	return h.customRts[k]
}

// Traffic 返回累计上游请求数与最后一次派发的 Unix 毫秒时间戳。
// 本地分叉专有（L2 桌宠 /api/pulse 的数据源），上游无此方法。
func (h *Handler) Traffic() (int64, int64) {
	return h.traffic.Load(), h.lastReq.Load()
}

// SetModelFallbacks 热更新模型降级链（面板保存后由 app 层回调；nil/空 = 清空禁用）。
func (h *Handler) SetModelFallbacks(rules []config.ModelFallbackRule) {
	h.setFallbacks(rules)
}

// setFallbacks 是 fallbacks 的唯一写入点：规则与别名索引在同一把锁内一起换，
// 派生只走 config.AliasIndex（单一来源，R129）。
func (h *Handler) setFallbacks(rules []config.ModelFallbackRule) {
	idx := config.AliasIndex(rules)
	h.fbMu.Lock()
	h.fallbacks = rules
	h.aliases = idx
	h.fbMu.Unlock()
}

// resolveAlias 把客户端请求名解析为别名指向的主力模型全路径。
// 命中时打一行 `alias resolved:` 日志（别名可观测性），未命中原样返回。
func (h *Handler) resolveAlias(model string) string {
	m := strings.TrimSpace(model)
	if m == "" {
		return model
	}
	h.fbMu.RLock()
	target, ok := h.aliases[m]
	h.fbMu.RUnlock()
	if !ok || target == "" {
		return model
	}
	log.Printf("alias resolved: %s -> %s", m, target)
	return target
}

// aliasTarget 返回别名指向的主力模型全路径（无别名返回空串），供 /v1/models 现拼条目用。
func (h *Handler) aliasTarget(name string) string {
	h.fbMu.RLock()
	defer h.fbMu.RUnlock()
	return h.aliases[strings.TrimSpace(name)]
}

// aliasEntries 返回按配置顺序排列的「别名 → 主力模型」对（给 /v1/models 现拼条目用）。
func (h *Handler) aliasEntries() [][2]string {
	h.fbMu.RLock()
	defer h.fbMu.RUnlock()
	out := make([][2]string, 0, len(h.aliases))
	for _, rule := range h.fallbacks {
		name := strings.TrimSpace(rule.Name)
		if target, ok := h.aliases[name]; ok && target != "" {
			out = append(out, [2]string{name, target})
		}
	}
	return out
}

// SetReasoningEfforts 热更新思考强度注入映射（面板保存后由 app 层回调；nil/空 = 清空禁用）。
func (h *Handler) SetReasoningEfforts(efforts map[string]string) {
	h.efMu.Lock()
	h.efforts = efforts
	h.efMu.Unlock()
}

func NewHandler(cfg Config) *Handler {
	if cfg.Runtimes == nil && cfg.Pool != nil && cfg.Upstream != nil {
		cfg.Runtimes = map[provider.Kind]*Runtime{
			provider.WorkBuddy: {Kind: provider.WorkBuddy, Pool: cfg.Pool, Upstream: cfg.Upstream, StaticModels: WorkBuddyStaticModels()},
		}
	}
	if cfg.MaxRequestBody > 0 {
		MaxRequestBody = cfg.MaxRequestBody
	}
	if cfg.HardCooldown <= 0 {
		cfg.HardCooldown = 12 * time.Hour
	}
	if cfg.SoftCooldown <= 0 {
		cfg.SoftCooldown = 60 * time.Second
	}
	if cfg.ErrThreshold <= 0 {
		cfg.ErrThreshold = 3
	}
	if cfg.ErrCooldown <= 0 {
		cfg.ErrCooldown = 10 * time.Minute
	}
	if cfg.RefreshSkew <= 0 {
		cfg.RefreshSkew = 10 * time.Minute
	}
	if cfg.StickyMaxRequests <= 0 {
		cfg.StickyMaxRequests = config.DefaultStickyMaxRequests
	}
	h := &Handler{cfg: cfg, mux: http.NewServeMux(), sticky: make(map[string]*stickyEntry), ledger: cfg.Ledger, stats: cfg.Stats, fallbacks: cfg.ModelFallbacks, aliases: config.AliasIndex(cfg.ModelFallbacks), efforts: cfg.ReasoningEfforts, repairPairing: cfg.RepairToolPairing}
	h.mux.HandleFunc("POST /v1/chat/completions", h.withAuth(h.chatCompletions))
	h.mux.HandleFunc("GET /v1/models", h.withAuth(h.models))
	// OpenAI Images 兼容端点（glm 渠道）：外部生图工具零改造接入。
	h.mux.HandleFunc("POST /v1/images/generations", h.withAuth(h.imagesGenerations))
	h.mux.HandleFunc("POST /v1/images/edits", h.withAuth(h.imagesEdits))
	h.mux.HandleFunc("GET /status", h.withAuth(h.status))
	h.mux.HandleFunc("GET /healthz", h.healthz)
	if cfg.WebUI != nil {
		// no-cache 强制浏览器每次 revalidate：embed 资源随二进制更新，若不加，
		// 浏览器长期用旧缓存会出现界面与后端版本不匹配（如新字段不渲染）。
		// 文件未变时 FileServer 回 304，开销可忽略。
		webSrv := http.FileServer(http.FS(cfg.WebUI))
		h.mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-cache")
			webSrv.ServeHTTP(w, r)
		}))
	}
	if cfg.AttachAPI != nil {
		cfg.AttachAPI(h.mux)
	}
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

// stickyKey 粘性路由 key（按渠道独立）
func (h *Handler) stickyKey(kind provider.Kind) string { return kind.String() }

// pickWithSticky 粘性路由选择账号。
// 优先使用上次成功路由的账号，直到：
//   - 账号进入冷却/禁用状态，或对该请求模型处于模型级冷却（429/6004 按模型限额）
//   - 连续成功请求达到 cfg.StickyMaxRequests 次（默认 50，config.server.sticky_max_requests），
//     自动轮换
//
// 任一条件触发则降级为 PickForModel(model) 选新账号并重置粘性记录。
func (h *Handler) pickWithSticky(rt *Runtime, model string) *auth.Auth {
	h.stickyMu.RLock()
	sticky := h.sticky[h.stickyKey(rt.Kind)]
	h.stickyMu.RUnlock()

	// 尝试粘性路由
	if sticky != nil && sticky.uid != "" && sticky.reqCount < sticky.maxReqs {
		acct := rt.Pool.AuthByUID(sticky.uid)
		if acct != nil {
			status, ok := rt.Pool.Status(sticky.uid)
			modelCooled := ok && status.ModelCooling != nil && status.ModelCooling[model].After(time.Now())
			if ok && !status.Cooling && !status.Disabled && !status.SessionDead && !modelCooled {
				// R146：粘性账号今天没有额度到期、而池内有账号今天有 ⇒ 立刻让位，
				// 并把粘性改钉到那个账号（会话粘性不丢）。低流量下 50 次阈值可能横跨数小时，
				// 快过期的额度等不起。
				if alt := h.yieldForExpiringToday(rt, model, sticky.uid, sticky.maxReqs, time.Now()); alt != nil {
					return alt
				}
				log.Printf("sticky route platform=%s uid=%s count=%d/%d",
					rt.Kind, sticky.uid, sticky.reqCount, sticky.maxReqs)
				return acct
			}
		}
	}

	// 降级：选择对当前模型可用的、余额最高的 healthy 账号
	acct := rt.Pool.PickForModel(model)
	if acct == nil {
		return nil
	}

	// 新建粘性记录
	h.stickyMu.Lock()
	h.sticky[h.stickyKey(rt.Kind)] = &stickyEntry{uid: acct.UID, maxReqs: h.cfg.StickyMaxRequests}
	h.stickyMu.Unlock()
	log.Printf("new sticky route platform=%s uid=%s maxReqs=%d", rt.Kind, acct.UID, h.cfg.StickyMaxRequests)
	return acct
}

// expiresToday unix 到期时刻是否落在「今天」桶（R105 单一口径：自然日 + 次日 00:00 的抖动缓冲）。
// 0 或负值 = 无到期信息，返回 false。
func expiresToday(unixSec int64, now time.Time) bool {
	if unixSec <= 0 {
		return false
	}
	return provider.ExpireBucketOf(time.Unix(unixSec, 0).Format(time.RFC3339), now) == provider.BucketToday
}

// yieldForExpiringToday 粘性让位（R146）：粘性账号今天没有额度到期、而池内最优账号今天有，
// 就把粘性改钉到最优账号并返回它。返回 nil 表示维持粘性。
//
// 必须与「会话粘性」共存：让位只发生一次，之后 sticky 记录指向新账号（reqCount 归零），
// 后续请求继续走同一账号，直到阈值或它变得不健康。
//
// maxReqs 沿用当前粘性记录的阈值（本地可由 config.server.sticky_max_requests 配置，
// 不能写死成上游默认的 50）。
func (h *Handler) yieldForExpiringToday(rt *Runtime, model, stickyUID string, maxReqs int, now time.Time) *auth.Auth {
	best := rt.Pool.PickForModel(model)
	if best == nil || best.UID == stickyUID {
		return nil
	}
	stExp, okSt := rt.Pool.EarliestExpireOf(stickyUID)
	bsExp, okBs := rt.Pool.EarliestExpireOf(best.UID)
	if !okSt || !okBs {
		return nil
	}
	// 两者都今天到期时保持粘性：否则两个账号会按到期时刻反复互抢，会话被拆碎。
	stToday := !stExp.IsZero() && expiresToday(stExp.Unix(), now)
	bsToday := !bsExp.IsZero() && expiresToday(bsExp.Unix(), now)
	if !bsToday || stToday {
		return nil
	}

	h.stickyMu.Lock()
	h.sticky[h.stickyKey(rt.Kind)] = &stickyEntry{uid: best.UID, maxReqs: maxReqs}
	h.stickyMu.Unlock()
	log.Printf("sticky yield platform=%s from=%s to=%s reason=expiring_today",
		rt.Kind, stickyUID, best.UID)
	return best
}

// stickySuccess 粘性路由成功：递增请求计数。
func (h *Handler) stickySuccess(rt *Runtime) {
	h.stickyMu.Lock()
	defer h.stickyMu.Unlock()
	key := h.stickyKey(rt.Kind)
	if e := h.sticky[key]; e != nil {
		e.reqCount++
	}
}

// stickyClear 粘性路由失败（错误/冷却）：清除粘性记录，下次请求强制重新选号。
func (h *Handler) stickyClear(rt *Runtime) {
	h.stickyMu.Lock()
	defer h.stickyMu.Unlock()
	delete(h.sticky, h.stickyKey(rt.Kind))
}

// StickyState 粘性路由快照片段（运行统计喂入用）。
type StickyState struct {
	UID   string
	Count int // 已连续成功请求数
	Max   int // 轮换阈值（默认 50）
}

// StickySnapshot 返回粘性路由快照（key = 渠道名，即 provider.Kind.String()）。
// 供运行统计引擎喂 ApplySticky——进程内直读取代 sidecar 对粘性日志行的解析；
// 无粘性记录的渠道不出现在结果里。
func (h *Handler) StickySnapshot() map[string]StickyState {
	h.stickyMu.RLock()
	defer h.stickyMu.RUnlock()
	out := make(map[string]StickyState, len(h.sticky))
	for k, e := range h.sticky {
		if e == nil || e.uid == "" {
			continue
		}
		out[k] = StickyState{UID: e.uid, Count: e.reqCount, Max: e.maxReqs}
	}
	return out
}

func (h *Handler) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if key := h.currentAPIKey(); key != "" {
			authz := r.Header.Get("Authorization")
			if !strings.HasPrefix(authz, "Bearer ") || strings.TrimPrefix(authz, "Bearer ") != key {
				writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "missing or invalid API key")
				return
			}
		}
		next(w, r)
	}
}

// SetAPIKey 运行时修改内层 API Key（面板可调用）。
func (h *Handler) SetAPIKey(key string) { h.apiMu.Lock(); defer h.apiMu.Unlock(); h.cfg.APIKey = key }

// CurrentAPIKey 读取当前生效的 API Key（供外层兼容层跟随面板修改）。
func (h *Handler) CurrentAPIKey() string { return h.currentAPIKey() }
func (h *Handler) currentAPIKey() string {
	h.apiMu.RLock()
	defer h.apiMu.RUnlock()
	return h.cfg.APIKey
}
func (h *Handler) healthz(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func (h *Handler) status(w http.ResponseWriter, r *http.Request) {
	accounts := map[string]any{}
	for _, k := range h.runtimeKinds() {
		rt := h.getRuntime(k)
		if rt != nil && rt.Pool != nil {
			accounts[k.String()] = rt.Pool.List()
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": accounts})
}

// 静态兜底表无上游能力数据，故不声明能力。
var workbuddyStaticModels = []provider.ModelInfo{
	{ID: "glm-5.2", ContextWindow: 131072}, {ID: "glm-5.1", ContextWindow: 131072}, {ID: "glm-5v-turbo", ContextWindow: 131072},
	{ID: "kimi-k2.7", ContextWindow: 131072}, {ID: "minimax-m3", ContextWindow: 131072}, {ID: "hy3", ContextWindow: 131072},
	{ID: "hy3-preview", ContextWindow: 131072}, {ID: "hy3-preview-agent", ContextWindow: 131072},
	{ID: "deepseek-v4-pro", ContextWindow: 131072}, {ID: "deepseek-v4-flash", ContextWindow: 131072},
}

// traework 静态兜底表同样无上游能力数据，不声明能力。
var traeworkStaticModels = []provider.ModelInfo{
	{ID: "glm-5.2"}, {ID: "glm-5-turbo"}, {ID: "glm-5"}, {ID: "DeepSeek-V4-Pro"}, {ID: "DeepSeek-V4-Flash"},
	{ID: "kimi-k2.6"}, {ID: "kimi-k2.7-code"}, {ID: "minimax-m3"}, {ID: "qwen3-coder"}, {ID: "Doubao-Seed-2.1-Pro"},
}

// traecode 静态兜底表：TraeCode（solo_agent）与 TraeWork（solo_work_lite）
// 下发的模型集**不同**，此表按 solo_agent 分组的实际下发清单整理（2026-09 实测）。
// 与 TraeWork 相比，TraeCode 独有 Doubao-Seed-Code / deepseek-v4.1-flash /
// glm-5.3-flash / kimi-k2.8-preview / qwen3.8-flash 等新版模型。
var traecodeStaticModels = []provider.ModelInfo{
	{ID: "Doubao-Seed-2.1-Pro"}, {ID: "Doubao-Seed-Evolving"}, {ID: "Doubao-Seed-2.1-Turbo"},
	{ID: "Doubao-Seed-Code"}, {ID: "DeepSeek-V4-Flash-Official"}, {ID: "DeepSeek-V4-Pro-Official"},
	{ID: "deepseek-v4.1-flash"}, {ID: "glm-5.3-flash"}, {ID: "glm-5.3"}, {ID: "glm-5.2"},
	{ID: "kimi-k3"}, {ID: "kimi-k2.8-preview"}, {ID: "minimax-m3"}, {ID: "qwen3.8-flash"},
	{ID: "qwen3.8-max"}, {ID: "qwen-3.7-plus"},
}

// dynamicModelsCache 保留给旧测试/旧单平台语义；实际多平台缓存放在 Runtime 内。
var dynamicModelsCache struct {
	sync.RWMutex
	ids      []provider.ModelInfo
	fetched  time.Time
	lastFail time.Time
}

const (
	dynamicModelsTTL        = time.Hour
	modelsFetchFailCooldown = 5 * time.Minute

	// maxModelsFetchAccounts 一次目录拉取最多尝试几个账号（R133）。
	// 目录是渠道级的，理论上要试到「有一个账号能给出目录」为止；但一个池若全是
	// 坏账号，逐个串行探测会让 /v1/models 首字节等上几十秒。3 个覆盖绝大多数
	// 真实场景（同人多开 / 少数号未开通），剩下的由负缓存与下一轮刷新兜底。
	maxModelsFetchAccounts = 3
)

// errEmptyModelCatalog 表示上游正常应答但目录为空（如账号未开通模型时 /models
// 返回空数组）。它不是传输/鉴权错误，但对「渠道维度」的目录来说等价于这次尝试
// 失败，需要换号重试。
var errEmptyModelCatalog = errors.New("upstream returned an empty model catalog")

func (h *Handler) models(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": h.modelList()})
}

// modelList 构造 /v1/models 的 data 数组。
//
// 别名条目（R129）**排在真实模型之前**，每次请求现拼、不进上游目录缓存：
// 别名表随降级链热更新即时生效，无需任何缓存失效通道。
// 能力字段**逐字段继承主力模型**（不新增任何推断），另带一个 alias 字段指向主力全路径。
// 沿用现有过滤：主力所在渠道未接入任何账号时该别名不出现。
func (h *Handler) modelList() []map[string]any {
	out := []map[string]any{}
	out = append(out, h.aliasModelEntries()...)
	for _, k := range h.runtimeKinds() {
		rt := h.getRuntime(k)
		if rt == nil || rt.Pool == nil || len(rt.Pool.List()) == 0 { // 只暴露已接入账号的平台
			continue
		}
		infos := h.fetchRuntimeModels(rt)
		if len(infos) == 0 {
			infos = rt.StaticModels
		}
		for _, mi := range infos {
			out = append(out, buildModelEntry(k, mi))
		}
	}
	return out
}

// aliasModelEntries 把别名表现拼成 /v1/models 条目（按降级链配置顺序）。
//
// 只做两件事：① 找到主力模型的 ModelInfo（找不到 = 主力所在渠道没接入账号 /
// 模型不在目录里 ⇒ 整个条目不出现，沿用现有过滤口径）；② 拿 buildModelEntry 的
// **同一份输出**换掉 id 并加 alias 字段。为什么不另写一份能力拼装：那等于给能力
// 字段开第二个来源，迟早与真实模型条目漂移（R49「不编造」+ 单一来源）。
func (h *Handler) aliasModelEntries() []map[string]any {
	pairs := h.aliasEntries()
	if len(pairs) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(pairs))
	for _, p := range pairs {
		name, target := p[0], p[1]
		kind, upstream, ok := provider.SplitModelID(target)
		if !ok {
			continue
		}
		rt := h.getRuntime(kind)
		if rt == nil || rt.Pool == nil || len(rt.Pool.List()) == 0 {
			continue // 主力渠道没接入账号：别名不出现
		}
		infos := h.fetchRuntimeModels(rt)
		if len(infos) == 0 {
			infos = rt.StaticModels
		}
		var found *provider.ModelInfo
		for i := range infos {
			if infos[i].ID == upstream {
				found = &infos[i]
				break
			}
		}
		if found == nil {
			continue // 主力模型不在当前目录：不凭空造一条条目
		}
		entry := buildModelEntry(kind, *found)
		entry["id"] = name
		entry["alias"] = target
		out = append(out, entry)
	}
	return out
}

// buildModelEntry 构造单条 /v1/models 条目。
// OpenAI 官方仅规定 id/object/created/owned_by，未定义能力字段；
// 多模态能力按 OpenRouter / llama.cpp 通行的 architecture.input_modalities 透传。
// 上游模型列表接口未返回能力信息时，按惯例回退为 ["text"]。
// 思考档位（issue #96）：按 Buddy2api v2.1.11 口径透传 reasoning 对象，
// 上游未声明档位时整个对象不出现（不编造；supports_reasoning 同理不输出）。
func buildModelEntry(k provider.Kind, mi provider.ModelInfo) map[string]any {
	// 对外 ID 与 provider.PublicModelID 同源：上游 ID 自带命名空间的渠道（cline 的 cline-free/*）
	// 直接透传上游 ID，不再拼 `<渠道>/`（决议 R59；旧的 cline/cline-free/* 仍可路由）。
	id := provider.PublicModelID(k, mi.ID)
	entry := map[string]any{"id": id, "object": "model", "created": 1753600000, "owned_by": k.String()}
	if mi.ContextWindow > 0 {
		entry["context_length"] = mi.ContextWindow
	}
	if mi.MaxTokens > 0 {
		entry["max_output_tokens"] = mi.MaxTokens
	}
	if mi.SupportsTools {
		entry["supports_tools"] = true
	}
	entry["architecture"] = map[string]any{
		"input_modalities": mi.InputModalities(),
		"modality":         mi.Modality(),
	}
	// supported_parameters 只列**已声明**的能力（R124）：工具 ⇒ tools/tool_choice，
	// 有档位 ⇒ reasoning/reasoning_effort；两者皆无则整个字段缺席（不是空数组）。
	// 刻意**不**声明 include_reasoning：本仓全仓零处理点（入站只吃 reasoning_effort 与
	// Responses 的 reasoning 对象），宣告一个我们不接的参数等于让客户端发了被静默忽略——
	// 与 R49「只透传声明，绝不编造」同一条红线。
	var params []string
	if mi.SupportsTools {
		params = append(params, "tools", "tool_choice")
	}
	if len(mi.ReasoningEfforts) > 0 || mi.DefaultReasoningEffort != "" {
		params = append(params, "reasoning", "reasoning_effort")
		reasoning := map[string]any{}
		if len(mi.ReasoningEfforts) > 0 {
			reasoning["supported_efforts"] = mi.ReasoningEfforts
		}
		if mi.DefaultReasoningEffort != "" {
			reasoning["default_effort"] = mi.DefaultReasoningEffort
		}
		if mi.CanDisableThinking != nil {
			reasoning["can_disable_thinking"] = *mi.CanDisableThinking
			// mandatory 只在上游明确给过 can_disable_thinking 时出现（三态指针）：
			// 未声明时不得脑补 mandatory:true。
			reasoning["mandatory"] = !(*mi.CanDisableThinking)
		}
		entry["reasoning"] = reasoning
		entry["supports_reasoning"] = true
	}
	if len(params) > 0 {
		entry["supported_parameters"] = params
	}
	return entry
}

func (h *Handler) fetchRuntimeModels(rt *Runtime) []provider.ModelInfo {
	if rt.Kind == provider.WorkBuddy { // 兼容旧单平台缓存观察点
		dynamicModelsCache.RLock()
		if len(dynamicModelsCache.ids) > 0 && time.Since(dynamicModelsCache.fetched) < dynamicModelsTTL {
			out := dynamicModelsCache.ids
			dynamicModelsCache.RUnlock()
			return out
		}
		if !dynamicModelsCache.lastFail.IsZero() && time.Since(dynamicModelsCache.lastFail) < modelsFetchFailCooldown {
			dynamicModelsCache.RUnlock()
			return nil
		}
		dynamicModelsCache.RUnlock()
	}
	rt.mu.RLock()
	if len(rt.models) > 0 && time.Since(rt.fetched) < dynamicModelsTTL {
		out := rt.models
		rt.mu.RUnlock()
		return out
	}
	if rt.Kind != provider.WorkBuddy && !rt.lastFail.IsZero() && time.Since(rt.lastFail) < modelsFetchFailCooldown {
		rt.mu.RUnlock()
		return nil
	}
	rt.mu.RUnlock()
	// 多账号回退（R133）：模型目录是**渠道维度**的，而 Pick 只取一个账号。
	// 只要池里有一个「拉不到目录」的账号——未开通模型时返回空目录、token 失效返回 401——
	// 单次 Pick 抽中它的那一刻，整条渠道的模型面就归零并进 5 分钟负缓存。
	// 因此「拉不到」不等于「渠道没有模型」：换下一个账号重试，只有所有候选都失败
	// 才认领渠道级失败（与旧语义一致，进负缓存）。
	// 上限 3 个：一个池若全是坏账号（20 个），逐个串行探测会让 /v1/models 首字节
	// 等上几十秒；3 个覆盖绝大多数真实场景，剩下的由负缓存与下一轮刷新兜底。
	tried := make(map[string]bool, maxModelsFetchAccounts)
	var (
		lastUID string
		lastErr error
		infos   []provider.ModelInfo
	)
	for attempt := 0; attempt < maxModelsFetchAccounts; attempt++ {
		acct := rt.Pool.PickExcluding(tried)
		if acct == nil {
			break
		}
		tried[acct.UID] = true
		lastUID = acct.UID
		// 401 自愈：与费率路径（RefreshPricing）同款——拉取前先检查 token 有效性，
		// 过期先 refresh + 落盘。否则冷启动时 qodercn/qodercom 等无静态兑底渠道
		// 拿过期 token 拉 FetchModels → 401 → 静默失败 → 负缓存 5min，
		// 费率面板整组消失，最坏要等 30min ticker 才补拉（不变量 19）。
		if acct.NeedsRefresh(10 * time.Minute) {
			if err := rt.Upstream.RefreshToken(acct); err != nil {
				log.Printf("models fetch token refresh failed platform=%s uid=%s err=%v", rt.Kind, acct.UID, err)
			} else if serr := acct.SaveAtomic(); serr != nil {
				log.Printf("models fetch token save failed platform=%s uid=%s err=%v", rt.Kind, acct.UID, serr)
			}
		}
		got, err := rt.Upstream.FetchModels(acct)
		if err == nil && len(got) > 0 {
			infos = got
			break
		}
		lastErr = err
		if err == nil {
			lastErr = errEmptyModelCatalog
		}
		// 换号重试时同样逐条留痕，否则用户只看到渠道消失、查不到是谁拖垮的。
		log.Printf("models fetch failed platform=%s uid=%s err=%v n=%d", rt.Kind, acct.UID, lastErr, len(got))
	}
	if len(infos) == 0 {
		// 失败不再静默：无静态兑底渠道（qodercn/qodercom）整组消失时，
		// 至少日志里要有原因可查（曾致 issue #40 复发 40 分钟无法定位）。
		now := time.Now()
		rt.mu.Lock()
		rt.lastFail = now
		rt.mu.Unlock()
		if rt.Kind == provider.WorkBuddy {
			dynamicModelsCache.Lock()
			dynamicModelsCache.lastFail = now
			dynamicModelsCache.Unlock()
		}
		if lastUID != "" {
			log.Printf("models fetch failed platform=%s uid=%s err=%v n=0 (no account yielded a catalog, tried=%d)",
				rt.Kind, lastUID, lastErr, len(tried))
		}
		return nil
	}
	now := time.Now()
	rt.mu.Lock()
	rt.models = infos
	rt.fetched = now
	rt.lastFail = time.Time{}
	rt.mu.Unlock()
	if rt.Kind == provider.WorkBuddy { // 兼容旧测试观察点
		dynamicModelsCache.Lock()
		dynamicModelsCache.ids = infos
		dynamicModelsCache.fetched = now
		dynamicModelsCache.lastFail = time.Time{}
		dynamicModelsCache.Unlock()
	}
	return infos
}

func (h *Handler) chatCompletions(w http.ResponseWriter, r *http.Request) {
	body, err := ReadBodyLimited(r)
	if err != nil {
		if errors.Is(err, errTooLarge) {
			writeOpenAIError(w, http.StatusRequestEntityTooLarge, "request_too_large", err.Error())
		} else {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		}
		return
	}
	var peek struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	// 解析错误不再静默（issue #30）：截断/损坏的 body 若吞掉错误会误报 invalid_model
	if err := json.Unmarshal(body, &peek); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body: "+err.Error())
		return
	}
	// 别名解析（R129）：别名是主力模型的另一个名字，命中即等价于请求主力模型。
	// 只在**入口**解析一次，reqModel 是后续一切（路由 / 容量判定 / 降级链 / 记账 /
	// 档位注入）的输入；clientModel 仍保留客户端原话，只用于回填响应与降级标注。
	reqModel := h.resolveAlias(peek.Model)
	rt, model, err := h.runtimeForModel(reqModel)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_model", err.Error())
		return
	}
	clientModel := peek.Model // 客户端请求的原始模型名（可能是别名），回填进响应
	// 诊断：记录上下文构成摘要（config.body_log 关闭时立即返回，无实际开销）。
	// 必须放在 rewriteModel 之前——要记的是客户端发来的原始体。
	if h.ledger != nil {
		h.ledger.TraceBody(rt.Kind.String(), clientModel, body)
	}
	// 悬空 tool_call 修补（repair_tool_pairing，本仓 R173/L27）：上游断流会在客户端历史里
	// 留下「assistant 声明了 tool_calls 但没有对应 tool 结果」的残缺记录，此后每轮请求都被
	// 上游整体拒收（workbuddy 11148），会话报废且换模型无效（坏的是历史不是模型）。
	//
	// 为什么在 server 层做（而不是只在渠道的 PrepareBody 里）：自定义渠道完全不走
	// PrepareBody，走 upstream.PrepareBody 的渠道也只覆盖「id 非空」的形态——修在这一层
	// 对所有渠道一致生效。判据只有一份实现（internal/upstream.RepairToolPairing）。
	if h.repairEnabled() && upstream.QuickToolPairing(body) {
		if fixed, changed, nd, no, mv := upstream.RepairToolPairing(body); changed {
			log.Printf("tool pairing repaired platform=%s model=%s dangling=%d orphan=%d moved=%d",
				rt.Kind, clientModel, nd, no, mv)
			body = fixed
		}
	}
	// 统计/流水的归一 ID：新旧写法（cline-free/x 与 cline/cline-free/x）归一到同一串，
	// 否则同一模型会在用量榜/请求日志里裂成两行（R59）；其余渠道为恒等变换。
	// 别名已在上面解析成主力全路径 ⇒ 账本记的永远是主力模型，用量榜不会出现别名（R129）。
	canonModel := provider.CanonicalModelID(reqModel)
	// 模型降级链：请求模型在本渠道已无账号可承载（no_healthy_account 的两种形态——
	// 「模型全冷」或「整渠道全灭」，pickWithSticky 必败）时，按用户配置的链找第一个
	// 仍有可用账号的备胎模型顶上；备胎可跨渠道，渠道全灭时不至于直接 503。
	// 仅此场景触发，正常路由零开销；不粘滞——每个请求都按原模型重新判定，上游解冻即自动切回。
	// fbApplied=实际备胎全路径（用于把响应 model 字段/X-Model-Fallback 头告知 agent）；
	// dispModel=写进响应的模型名（无降级=客户端请求名，保持官方「回填请求名」语义；降级=备胎全路径，
	// agent 读 chunk.model / resp.model 即可感知实际执行模型）。
	var fbApplied string
	fbID, primaryAvail := h.pickModelFallback(rt, model, false)
	if fbID != "" {
		if rt2, m2, err := h.runtimeForModel(fbID); err == nil {
			log.Printf("model fallback platform=%s from=%s to=%s", rt.Kind, clientModel, fbID)
			// 响应头标注实际备胎（必须在任何 WriteHeader 之前；sw 透传 Header）
			w.Header().Set("X-Model-Fallback", clientModel+" -> "+fbID)
			rt, model = rt2, m2
			fbApplied = fbID
		}
	}
	dispModel := clientModel
	if fbApplied != "" {
		dispModel = fbApplied
		// 记账归属实际执行模型（上游 v2.9.0 #148）：谁实际消耗 token/积分就记在谁名下；
		// 原请求名→备胎的对照由日志行 + 面板「降级记录」+ X-Model-Fallback 头承担。
		canonModel = provider.CanonicalModelID(fbApplied)
	}
	// 降级事件喂入运行统计（面板「降级记录」区块）：降级命中记一条；未降级且
	// 原模型容量在位时拿本请求当恢复探针（本请求后续成败不影响，
	// 恢复语义=「重新有可用账号」而非「重新请求成功」）。
	if h.stats != nil {
		switch {
		case fbApplied != "":
			h.stats.NoteFallback(clientModel, fbApplied, time.Now())
		case primaryAvail:
			h.stats.NoteFallbackRecovery(clientModel, time.Now())
		}
	}
	body, err = rewriteModel(body, model)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	// 思考强度注入：客户端未传 reasoning_effort 且面板配置命中（按客户端请求模型 ID 匹配，
	// 含 `*` 全局默认）时补上档位。未配置 = 零开销直通（applyEffort 内部快检）；
	// 注入失败仅记日志、原 body 照发，绝不因此中断请求。
	body = h.applyEffort(body, reqModel)

	// 运行统计插桩：每客户端请求一行（最终结果；中间换号尝试不逐行——对齐 sidecar 口径）。
	// TTFB 由 statWriter 记首字节，耗时/吞吐在出口由 defer 收口；
	// Status 未显式赋值 = 成功写回（200）。
	var statRow statsEngine.ReqRow
	statRow.Model = canonModel
	if peek.Stream {
		statRow.Mode = "流"
	} else {
		statRow.Mode = "非流"
	}
	sw := &statWriter{ResponseWriter: w, start: time.Now()}
	w = sw // 此后所有写出（流式/非流式/透传错误）统一经 sw 计时
	if h.stats != nil {
		defer func() {
			now := time.Now()
			statRow.Time = now.Format("01-02 15:04:05")
			statRow.TTFBMs = sw.ttfbMs
			statRow.TotalSec = now.Sub(sw.start).Seconds()
			// 单行 tok/s 用**端到端**口径（token ÷ 总耗时）：这一行要回答
			// 「这个请求我等了多久才等到这些 token」，因此排队与 prefill 必须
			// 计入分母。旧口径（减去 TTFB）会给 33 秒只吐 93 token 的请求标
			// 309 tok/s，与实际感知完全相反（R147）。
			if statRow.Tok > 0 && statRow.TotalSec > 0 {
				statRow.TokPerSec = float64(statRow.Tok) / statRow.TotalSec
			}
			if statRow.Status == 0 {
				statRow.Status = http.StatusOK
			}
			h.stats.AddRequestRow(statRow)
		}()
	}

	var lastErr error
	// 最后一次上游错误的原始 status+body：候选耗尽时原样透传（而非包装成 503），
	// 客户端才能看到 6004 重置时间等上游细节。内容类错误在循环内已提前透传，不受影响。
	var lastStatus int
	var lastBody []byte
	var lastKind provider.ErrKind
	// 请求内降级重入：轮转耗尽且最后错误是「本渠道确实顶不住」（积分耗尽/模型饱和）时，
	// 同一请求内按降级链换备胎重入一次（客户端无感）。重入仅一次，防链式续跳。
	for fbAttempt := 0; ; fbAttempt++ {
		tried := map[string]bool{}
		lastErr, lastStatus, lastBody, lastKind = nil, 0, nil, provider.ErrNone
		// attempts：本次请求最多试几个号 = 渠道账号数（原 MaxRotate 已删）。
		// 每个号最多试一次（tried），是否真的换下一个由错误类别决定——
		// kind.Rotatable() 为假、或传输层/5xx 这类「换号必撞同一面墙」的错误直接返回，
		// 这样「试满所有号」与「立即失败」两种语义都由错误类型决定，不再有魔法数字上限。
		attempts := len(rt.Pool.List())
		if attempts <= 0 {
			attempts = 1
		}
		for i := 0; i < attempts; i++ {
			acct := h.pickWithSticky(rt, model)
			if acct == nil {
				break
			}
			if tried[acct.UID] {
				// 粘性路由选回已尝试的账号，清除粘性记录后重试
				h.stickyClear(rt)
				acct = rt.Pool.PickExcludingForModel(tried, model)
				if acct == nil {
					break
				}
			}
			tried[acct.UID] = true
			// 三种协议（Chat / Responses / Anthropic Messages）都经 internal/gateway
			// 以 in-process 落到本函数（见 gateway.go 对 "/v1/chat/completions" 的调用），
			// 故此处埋一个计数即全覆盖，无需在各兼容层分别埋点。
			h.traffic.Add(1)
			h.lastReq.Store(time.Now().UnixMilli())
			if acct.NeedsRefresh(h.cfg.RefreshSkew) {
				log.Printf("refresh start platform=%s uid=%s reason=request", rt.Kind, acct.UID)
				// 单飞 + 内层重检：同一账号的并发请求只放一次刷新出去。这一步最关键 ——
				// refresh_token 是单会话的，并发刷新必然一方拿到 refresh_conflict，而失败方
				// 会被下面这个分支推进冷却（默认 10 分钟），表现为「一并发就 503」。
				if err := provider.RefreshOnce(acct, func() error {
					if !acct.NeedsRefresh(h.cfg.RefreshSkew) {
						return nil // 已被并发的另一次刷新刷过
					}
					if rerr := rt.Upstream.RefreshToken(acct); rerr != nil {
						return rerr
					}
					if serr := acct.SaveAtomic(); serr != nil {
						log.Printf("refresh save failed platform=%s uid=%s err=%v", rt.Kind, acct.UID, serr)
					}
					return nil
				}); err != nil {
					log.Printf("refresh failed platform=%s uid=%s err=%v", rt.Kind, acct.UID, err)
					lastErr = err
					h.stickyClear(rt)
					// 本机网络/DNS 挂着时（`dial tcp: lookup ...: no such host`、connection refused），
					// 所有账号都刷不出来，换号必撞同一面墙 ⇒ 直接 502，别把 N×超时堆满，
					// 更不能把账号记进冷却（那是本机网络故障，不是凭据问题）。
					if isNetworkError(err) {
						log.Printf("refresh failed by network platform=%s uid=%s（不换号、不计账号错误）err=%v",
							rt.Kind, acct.UID, err)
						statRow.Status = http.StatusBadGateway
						writeOpenAIError(w, http.StatusBadGateway, "upstream_error", err.Error())
						return
					}
					// 账号侧问题：只有「恰好要刷新」的号受影响，其余号 token 仍有效 ⇒ 换下一个号。
					// 登录态死标 SessionDead（可自愈：重登后按 auth 文件 mtime 自动清除），
					// 不再用 Disable —— 那会把一个可恢复的会话失效永久钉成「手动停用」。
					var ue *provider.Error
					if errors.As(err, &ue) && ue.Kind == provider.ErrSessionDead {
						rt.Pool.MarkSessionDead(acct.UID, "refresh: "+err.Error())
					} else {
						rt.Pool.Cooldown(acct.UID, pool.CoolErr, h.cfg.ErrCooldown, "refresh: "+err.Error())
					}
					continue
				}
				log.Printf("refresh success platform=%s uid=%s expires_at=%d", rt.Kind, acct.UID, acct.ExpiresAt)
			}
			rc, status, respBody, terr := rt.Upstream.ChatStream(acct, body)
			if terr != nil {
				lastErr = terr
				h.stickyClear(rt)
				// 传输层错误（连接超时 / 拒连 / 等响应头超时）：同一渠道所有账号打的是**同一个
				// host**，网络层故障与账号无关 ⇒ 换号必然撞同一面墙，而且单次可长达 120s。
				// 直接 502 把重试交给客户端（原逻辑：多号渠道轮 3 次 = 最长 6 分钟白等）。
				// 也不计入账号错误（2026-10-20）：一次本机网络抖动不该把整池账号打成冷却。
				// 单账号渠道（oczen）本来就是这条语义，现在统一。
				log.Printf("upstream transport error platform=%s uid=%s（不换号、不计账号错误）err=%v",
					rt.Kind, acct.UID, terr)
				statRow.Status = http.StatusBadGateway
				writeOpenAIError(w, http.StatusBadGateway, "upstream_error", terr.Error())
				return
			}
			if status >= 400 {
				statRow.Status = status // 所有透传出口（单账号/请求级/惩罚后）共用
				h.stickyClear(rt)
				kind := rt.Upstream.Classify(status, string(respBody))
				// 单账号渠道：任何账号级惩罚都等于整条渠道下线，故一律原文透传、不罚账号。
				// 尤其在 429（唯一需要的背压）上：冷却后后续请求会在挑号阶段被挡成
				// no_healthy_account，反而不如透传 429 让客户端按 Retry-After 自行重试。
				if rt.SingleAccount {
					// 402（权益不足）例外：账号本身健康，同号其他模型照常可用，只冷却「账号×该模型」
					// ——下一次请求挑号阶段即「模型全冷」，自动触发降级链顶替；本次仍原文透传。
					if kind == provider.ErrHardCredit {
						rt.Pool.CooldownModel(acct.UID, model, h.hardCooldown(), "402 权益不足")
						log.Printf("model cooldown (single-account 402) platform=%s uid=%s model=%s cooldown=%s",
							rt.Kind, acct.UID, model, h.hardCooldown())
					}
					// 日志点明错误性质与上游原文：旧文案（「不罚账号」）会让用户看到 403 时
					// 误以为「工具把这个错误当成了请求级问题」，掩盖了真实原因（issue #117）。
					log.Printf("upstream error platform=%s uid=%s status=%d kind=%s body=%s（单账号渠道无号可轮换，故原样透传、不冷却）",
						rt.Kind, acct.UID, status, kind, truncateBody(respBody))
					transparentError(w, status, respBody)
					return
				}
				switch kind {
				case provider.ErrHardCredit:
					rt.Pool.Cooldown(acct.UID, pool.CoolHard, h.hardCooldown(), "余额/权益不足")
				case provider.ErrSoftRate:
					// 429/6004 上游按模型限额（「您也可以切换其他模型继续使用」）：
					// 只冷却该账号的该模型，同号其他模型继续参与选号；
					// 短时间内第二个模型也撞墙时 CooldownModel 会升级整号冷却（防上游按账号计时）。
					// 冷却时长按 6004 响应体的真实重置点解析（#82）：固定 60s 与上游「按重置点解封」
					// 不符，解析失败/非正回退 SoftCooldown；升级时整号冷却到最晚重置点。
					escalated := rt.Pool.CooldownModel(acct.UID, model, h.softRateCooldown(string(respBody)), "429 rate limit")
					if escalated {
						log.Printf("model cooldown escalated to account platform=%s uid=%s model=%s", rt.Kind, acct.UID, model)
					} else {
						log.Printf("model cooldown platform=%s uid=%s model=%s", rt.Kind, acct.UID, model)
					}
				case provider.ErrSessionDead:
					// 登录态失效不再混入「停用」：标记 SessionDead（挑号跳过 + 面板徽标 +
					// 重登后按 auth 文件 mtime 自动清除），避免用户看不出该做什么（#134）。
					rt.Pool.MarkSessionDead(acct.UID, truncateBody(respBody))
				case provider.ErrNotFound:
					rt.Pool.Cooldown(acct.UID, pool.CoolSoft, h.cfg.SoftCooldown, "upstream 404")
				case provider.ErrContentBlocked, provider.ErrPromptTooLong, provider.ErrImageInvalid,
					provider.ErrBadParams, provider.ErrPassthrough:
					// 内容拦截 / 上下文超限 / 图片无效 / 出站 body 不合格 / 请求级拒绝：
					// 不冷却不熔断不计错，直接透传原文回客户端。
					// 这些是请求内容或请求形态问题，与账号健康无关，轮转白费时间且浪费好号配额。
					//
					// ⚠️ ErrImageInvalid 与 ErrBadParams 的 ErrKind 注释早已写着「不罚号不轮转」，
					// 但本 case 曾漏掉它们 ⇒ 落到 default 做 NoteError 计数，等于拿客户端的问题
					// 惩罚健康账号（2026-10-19 摘取上游修复）。
					//
					// 2026-11-23 摘取上游 R159/R160：这条路径此前一行日志都不写，只回写响应体。
					// 实测事故——小浣熊（raccoon）上游按 content_filter 拒绝请求时，网关侧
					// data/app.log 全量零命中，只能靠反查客户端会话记录才定住「400 是上游报的
					// 还是网关报的」。请求级错误不罚号，但它确实发生了，必须留证据：
					// 记 status + kind + 上游原文摘要，并标注「不罚号、不轮换」。
					// 只记日志，判定/冷却/透传行为一字未改。
					log.Printf("upstream error platform=%s uid=%s model=%s status=%d kind=%s body=%s（请求级错误：不罚号、不轮换，原样透传）",
						rt.Kind, acct.UID, model, status, kind, truncateBody(respBody))
					transparentError(w, status, respBody)
					return
				case provider.ErrModelBlocked:
					// (账号,模型) 级负缓存避让，不是账号故障：只冻这一个模型，
					// 否则「一个模型不存在」会拖垮同账号下所有模型。
					// CooldownModel 在「≥2 个模型同时冷」时才升级整号冷却。
					escalated := rt.Pool.CooldownModel(acct.UID, model, h.cfg.SoftCooldown, kind.String())
					log.Printf("model cooldown platform=%s uid=%s model=%s escalated=%v reason=%s",
						rt.Kind, acct.UID, model, escalated, kind)
					transparentError(w, status, respBody)
					return
				case provider.ErrWafBlock, provider.ErrAccountFault:
					// 账号级风控/授权故障：软冷却，不累计错误计数。
					rt.Pool.Cooldown(acct.UID, pool.CoolSoft, h.cfg.SoftCooldown, kind.String())
					if kind != provider.ErrAccountFault {
						transparentError(w, status, respBody)
						return
					}
				case provider.ErrClient:
					// 请求内容/形态类 4xx（如 workbuddy 11148 工具调用与结果不配对）：
					// 错误跟着请求体走，换号必然同样拒收——不累计错误计数。否则一个
					// 坏会话的客户端重试风暴能在几分钟内把全池账号记满冷却（阈值默认 3），
					// 面板呈现「渠道自己挂了」假象，且诱发无意义的模型降级链触发。
					// 仅轮转以兼容「同模型不同账号权益差异」场景；候选耗尽后透传最后
					// 错误（与上游分类器注释「BadParams：不罚号但仍轮转」对齐）。
				case provider.ErrQueued:
					// 上游把「排队」当 4xx 下发（同 10605 的另一种形态）：只冷却「号×模型」，不罚整号。
					// 冷却时长取响应里的 retryAfter/重置点，换号可能命中不同队列。
					rt.Pool.CooldownModel(acct.UID, model, h.softRateCooldown(string(respBody)), "model queued")
					log.Printf("model queued (http %d) platform=%s uid=%s model=%s", status, rt.Kind, acct.UID, model)
				case provider.ErrServer:
					// 5xx 默认不计入账号错误（2026-10-20 摘取上游 v2.9.2）：
					// 账号本身完全健康，记到凭据头上既不合因果，也会把一次上游故障
					// 放大成整条渠道下线。轮转保留（ErrServer 仍 Rotatable）。
					if rt.CountServerErrorAsAccountFault {
						rt.Pool.NoteError(acct.UID, h.cfg.ErrThreshold, h.cfg.ErrCooldown)
						log.Printf("upstream server error platform=%s uid=%s status=%d（渠道显式要求计入账号错误）",
							rt.Kind, acct.UID, status)
					} else {
						log.Printf("upstream server error platform=%s uid=%s status=%d（不计入账号错误）",
							rt.Kind, acct.UID, status)
					}
				default:
					rt.Pool.NoteError(acct.UID, h.cfg.ErrThreshold, h.cfg.ErrCooldown)
				}
				// 账号级错误（限流/欠费/登录态死/5xx/账号故障等）：换下一个账号重试本请求，
				// 全部候选耗尽后才把最后一个上游错误透传给客户端（-p4 前此处直接 return，
				// 导致客户端看到本可避免的 429/402）。内容类错误在上方 case 中已提前返回。
				if kind.Rotatable() {
					log.Printf("rotate platform=%s uid=%s kind=%s status=%d body=%s",
						rt.Kind, acct.UID, kind, status, truncateBody(respBody))
					lastErr = fmt.Errorf("upstream %s (http %d): %s", kind, status, truncateBody(respBody))
					lastStatus = status
					lastBody = respBody
					lastKind = kind
					continue
				}
				transparentError(w, status, respBody)
				return
			}
			defer rc.Close()
			rt.Pool.NoteSuccess(acct.UID)
			h.stickySuccess(rt)
			// 轮转内换号成功时复位状态码：上一号的 429 不能记到这条成功请求上。
			statRow.Status = 0
			if peek.Stream {
				usage, serr := rt.Upstream.Stream(w, rc, dispModel)
				cu := cacheUsageOf(usage) // 缓存命中（上游未上报时 reported=false，面板显示「—」）
				// 记 token 流水（成功请求口径；usage 缺失记 0 token 仅计请求数）。
				// 记账失败不干扰主流程——锦上添花功能。
				if h.ledger != nil {
					pt, ct, src := usageTokens(usage)
					h.ledger.AppendUsage(ledger.UsageEntry{Ch: rt.Kind.String(), UID: acct.UID,
						Model: ledgerModelOf(dispModel), PT: pt, CT: ct, CR: cu.cached, CRC: cu.reported, Src: src})
				}
				// 运行统计：模型维度记账（有 usage 才计，对齐 sidecar 的 u.found 语义）。
				if h.stats != nil {
					pt, ct, _ := usageTokens(usage)
					if pt > 0 || ct > 0 {
						h.stats.AddUsage(canonModel, pt, ct, usageCredit(usage), sw.ttfbMs, cu.cached, cu.reported, time.Now())
						// 滑动窗口吞吐：把 completion token 按「每秒写帧数占比」摊到秒桶，
						// 面板显示窗口内平均 tok/s。为什么不在这里算比值：分母用
						// 「总耗时 − TTFB」会把排队/prefill 整段抹掉（实测小浣熊夸大
						// 3.56×），而单请求比值本身也无法表达「某一秒吐出多少」——
						// 上游吞吐每秒都在变（见 docs/adr/accepted/r132-*.md）。
						h.stats.AddTput(canonModel, ct, sw.chunks, time.Now())
						statRow.Tok = ct
					}
					statRow.Credit = usageCredit(usage)
				}
				if serr != nil {
					// 思考链死循环（发癫）命中：模型/请求级问题，不罚账号（换号必然复现），
					// 错误帧已透传给客户端，由下游 agent 自行重试。仅记日志。
					var lge *loopguard.Error
					if errors.As(serr, &lge) {
						log.Printf("reasoning loop intercepted platform=%s uid=%s model=%s kind=%s reason=%s",
							rt.Kind, acct.UID, clientModel, lge.Hit.Kind, lge.Hit.Reason)
						return
					}

					// 排队提示（qodercn 10605 isQueued）：上游把「模型拥塞」当成 HTTP 200 里的
					// 一帧业务错误下发，此刻 **一字节未写** ⇒ 冷却「号×该模型」后换下一个号。
					//
					// 若不识别：这帧没有 choices，会被当普通 chunk 透传 ⇒ 客户端只有一个空 delta，
					// 界面停在「正在等待模型…」，直到网关 180s 后掐断（2026-10-20 实录：
					// 180.3/180.7/180.8s 三次，每轮扣掉 3 分钟，且零 token 计费）。
					var qe *provider.Queued
					if errors.As(serr, &qe) && !sw.written {
						h.stickyClear(rt)
						rt.Pool.CooldownModel(acct.UID, model, qe.Cooldown(), "model queued")
						clearSSEHeaders(w) // StreamCapture 已写进 header 的 SSE 头必须撤掉
						log.Printf("model queued platform=%s uid=%s model=%s %s（换下一个账号，冷却 %s）",
							rt.Kind, acct.UID, model, qe.Error(), qe.Cooldown())
						lastErr = qe
						lastStatus = http.StatusTooManyRequests
						lastBody = queuedBody(qe)
						lastKind = provider.ErrQueued
						continue
					}
					// 其余「首帧即错误、一字节未写」的分类错误（典型：qodercom 的 envelope 403 里
					// 包着 code 110/112 额度耗尽帧 → ErrHardCredit）：此刻换号还来得及，不应当作
					// 「已写流的残留错误」只罚不换（那样 5 个号全耗尽时客户端只能干等下次请求）。
					if !sw.written && len(rt.Pool.List()) > 1 {
						var secW provider.StreamErrorClassifier
						if errors.As(serr, &secW) && secW.Kind().Rotatable() {
							kind := secW.Kind()
							h.stickyClear(rt)
							switch kind {
							case provider.ErrHardCredit:
								rt.Pool.Cooldown(acct.UID, pool.CoolHard, h.hardCooldown(), "stream 402 权益不足")
							case provider.ErrSoftRate:
								rt.Pool.CooldownModel(acct.UID, model, h.softRateCooldown(serr.Error()), "stream 429 限流")
							case provider.ErrSessionDead:
								rt.Pool.MarkSessionDead(acct.UID, serr.Error())
							case provider.ErrAccountFault:
								rt.Pool.Cooldown(acct.UID, pool.CoolSoft, h.cfg.SoftCooldown, "stream account fault")
							default:
								rt.Pool.NoteError(acct.UID, h.cfg.ErrThreshold, h.cfg.ErrCooldown)
							}
							clearSSEHeaders(w)
							log.Printf("stream error before write platform=%s uid=%s model=%s kind=%s（换下一个账号）err=%v",
								rt.Kind, acct.UID, model, kind, serr)
							lastErr = serr
							lastKind = kind
							// 额度耗尽透 402（付费墙语义），其余保留上游原始状态码。
							lastStatus = http.StatusPaymentRequired
							if pe := (*provider.Error)(nil); errors.As(serr, &pe) && pe.Status >= 400 {
								lastStatus = pe.Status
							}
							lastBody = []byte(serr.Error())
							continue
						}
					}
					// 上游中断/空流已尽力透传，错误仅在日志可见。
					// 必须带耗时与 TTFB（R58）：只有这个数字能把几种原因分开——
					// 耗时 ≈ 空闲阈值（idle.DefaultTimeout 300s / 各渠道 IdleReader 90s）
					// 且 TTFB 远小于它 ⇒ 看门狗掐的；耗时远小于阈值 ⇒ 上游自己断的。
					// 原先只记 err，两种完全同形，定位只能靠猜。
					log.Printf("stream relay end platform=%s uid=%s model=%s elapsed=%.1fs ttfb=%dms err=%v",
						rt.Kind, acct.UID, clientModel, time.Since(sw.start).Seconds(), sw.ttfbMs, serr)
					// 流内业务错误（traework SOLO 的 event:error，如 3004 限流）：
					// HTTP 200 与响应头早已发出，无法在同一请求内换号重试；唯一补救是把
					// 中招账号冷却掉——下次请求挑号会自动换到别的账号（粘性路由见
					// pickWithSticky 对 status.Cooling 的检查，故无需显式 stickyClear）。
					var sec provider.StreamErrorClassifier
					if errors.As(serr, &sec) {
						kind := sec.Kind()
						switch kind {
						case provider.ErrSoftRate:
							// 单号渠道（当前仅一个账号，如 loomy/小浣熊）：冷却 = 整条渠道下线，
							// 反不如透传——客户端已通过 SSE 收到上游原始限流错误（3004/429），
							// 会自行退避重试；与非流式「单账号不罚账号」口径一致。
							// SingleAccount 渠道（oczen）官方已有完整豁免语义，保持官方原样不重复覆盖。
							if len(rt.Pool.List()) <= 1 && !rt.SingleAccount {
								log.Printf("stream error passthrough platform=%s uid=%s kind=%s（单号渠道不罚账号，客户端自行重试）",
									rt.Kind, acct.UID, kind)
								break
							}
							rt.Pool.Cooldown(acct.UID, pool.CoolSoft, h.cfg.SoftCooldown, "stream business error: "+serr.Error())
							log.Printf("stream error cooled platform=%s uid=%s kind=%s cooldown=%s",
								rt.Kind, acct.UID, kind, h.cfg.SoftCooldown)
						case provider.ErrHardCredit:
							if len(rt.Pool.List()) <= 1 {
								// 单号渠道：余额/权益不足透传原文，客户端/用户直接看到真实原因（如充值），
								// 而不是被 503 掩盖成「渠道不可用」。账号本身不动，仅冷却「账号×该模型」，
								// 下一次请求挑号即「模型全冷」，自动走降级链顶替。
								rt.Pool.CooldownModel(acct.UID, model, h.hardCooldown(), "stream 402 权益不足")
								log.Printf("stream error model-cooldown platform=%s uid=%s model=%s kind=%s（单号渠道仅冷却该模型，原文透传）",
									rt.Kind, acct.UID, model, kind)
								break
							}
							rt.Pool.Cooldown(acct.UID, pool.CoolHard, h.hardCooldown(), "stream business error: "+serr.Error())
							log.Printf("stream error cooled platform=%s uid=%s kind=%s cooldown=%s",
								rt.Kind, acct.UID, kind, h.hardCooldown())
						case provider.ErrSessionDead:
							// 登录态失效：标记 SessionDead（挑号跳过 + 面板徽标），不再混入停用（#134）
							rt.Pool.MarkSessionDead(acct.UID, serr.Error())
							log.Printf("stream error session dead platform=%s uid=%s", rt.Kind, acct.UID)
						default:
							// 其余流内错误（如请求级拒绝）不罚账号，只记日志。
							log.Printf("stream error ignored platform=%s uid=%s kind=%s",
								rt.Kind, acct.UID, kind)
						}
					}
				}
				return
			}
			resp, err := rt.Upstream.Aggregate(rc, dispModel)
			if err != nil {
				// 流内嵌错误（如 qwenwork 402 权益不足）此时已带分类：模型级冷却，
				// 下一次请求挑号即「模型全冷」，自动走降级链顶替；本次仍返回错误。
				var asec provider.StreamErrorClassifier
				if errors.As(err, &asec) && asec.Kind() == provider.ErrHardCredit {
					rt.Pool.CooldownModel(acct.UID, model, h.hardCooldown(), "402 权益不足")
					log.Printf("model cooldown (aggregate 402) platform=%s uid=%s model=%s cooldown=%s",
						rt.Kind, acct.UID, model, h.hardCooldown())
				}
				statRow.Status = http.StatusBadGateway
				writeOpenAIError(w, http.StatusBadGateway, "upstream_parse", err.Error())
				return
			}
			if h.ledger != nil {
				u, _ := resp["usage"].(map[string]any)
				pt, ct, src := usageTokens(u)
				cu := cacheUsageOf(u)
				h.ledger.AppendUsage(ledger.UsageEntry{Ch: rt.Kind.String(), UID: acct.UID,
					Model: ledgerModelOf(dispModel), PT: pt, CT: ct, CR: cu.cached, CRC: cu.reported, Src: src})
			}
			writeJSON(w, http.StatusOK, resp)
			// 运行统计：必须在写回之后——此刻 statWriter 才记到首字节，TTFB 为真值。
			// 非流式一次性写回：无分帧时序可依，故不产生窗口速率样本
			// （前端显示「—」比显示一个端到端假速率更诚实）。
			if h.stats != nil {
				u, _ := resp["usage"].(map[string]any)
				pt, ct, _ := usageTokens(u)
				if pt > 0 || ct > 0 {
					cu := cacheUsageOf(u)
					h.stats.AddUsage(canonModel, pt, ct, usageCredit(u), sw.ttfbMs, cu.cached, cu.reported, time.Now())
					statRow.Tok = ct
				}
				statRow.Credit = usageCredit(u)
			}
			return
		}
		// 轮转耗尽：先按降级链就地换备胎重入一次（仅跨渠道，且只重入一次）。
		if fbAttempt == 0 && fallbackWorthy(lastKind) && !rt.SingleAccount {
			if fb2, _ := h.pickModelFallback(rt, model, true); fb2 != "" {
				if rt2, m2, err2 := h.runtimeForModel(fb2); err2 == nil {
					nb, err3 := rewriteModel(body, m2)
					if err3 == nil {
						log.Printf("model fallback platform=%s from=%s to=%s (in-request)", rt.Kind, clientModel, fb2)
						w.Header().Set("X-Model-Fallback", clientModel+" -> "+fb2)
						body = nb
						body = h.applyEffort(body, reqModel) // 与入口同参数；键已存在不碰（双注入守卫）
						rt, model = rt2, m2
						dispModel = fb2
						canonModel = provider.CanonicalModelID(fb2)
						statRow.Model = canonModel
						statRow.Status = 0 // 429 轮转已污染；成功出口靠 Status==0 记 200
						if h.stats != nil {
							h.stats.NoteFallback(clientModel, fb2, time.Now())
						}
						continue
					}
					log.Printf("model fallback body rewrite failed platform=%s to=%s err=%v（维持原样透传）", rt.Kind, fb2, err3)
				}
			}
		}
		// 候选耗尽但轮换中有上游错误：优先透传最后一个上游原始响应（保持上游语义，
		// 如 429+6004 重置时间；本次请求确实逐号尝试过，包装成 503 反而丢信息）。
		if lastStatus > 0 && lastBody != nil {
			if lastKind == provider.ErrQueued {
				// 全号排队：给合规的重试信号（与 body 里的 retry_after_seconds 一致）。
				w.Header().Set("Retry-After", "30")
			}
			// 429 软限流透传前也补 Retry-After。
			//
			// 动机（实测 2026-10-31）：raccoon 的 429 报文里没有任何重置时间戳
			// （{"code":"user_model_rate_limited","message":"您的模型请求频率超限，请稍后重试"}），
			// 故 softRateCooldown 落回固定窗口，而客户端拿不到重试信号后自己按默认策略退避
			// （实测 22s）→ 正好撞进冷却窗口 → 又吃一次 429。
			// 把同一信号透给客户端：上游给了就照抄，没给就兜底 60s（与 SoftCooldown 同值）。
			//
			// 为什么兜底 60s 而不是官方指数退避的首次值 1s：官方 429 后立刻放弃
			// （is_fatal=True、2.5s 结束、total_tokens=0），真正恢复靠静默等分钟级窗口。
			// 给 1s 会让客户端每秒一撞、把窗口越撞越长。
			//
			// ⚠️ 只在本分支**尚未**设过 Retry-After 时生效：排队（ErrQueued）也是 429 且上一步
			// 已按上游 retry_after_seconds 给了 30，覆盖它会把排队语义改坏。
			if lastKind == provider.ErrSoftRate || lastStatus == http.StatusTooManyRequests {
				if w.Header().Get("Retry-After") == "" {
					retry := "60"
					if ra, ok := clientRetryAfter(lastBody); ok {
						retry = ra
					}
					w.Header().Set("Retry-After", retry)
				}
			}
			transparentError(w, lastStatus, lastBody)
			return
		}
		break
	}
	// 渠道没有可用账号：区分「未绑定账号」与「全部冷却/禁用」，给出可操作的引导。
	// 客户端（如 Claude Code/Codex）只看到这条错误，必须足以让用户知道去面板做什么。
	statRow.Status = http.StatusServiceUnavailable
	sts := rt.Pool.List()
	now := time.Now()
	var bound, disabled, cooling, modelAvail int
	var earliest time.Time // 全池对该模型最早的解冻时刻（账号级与模型级冷却取最小）
	consider := func(t time.Time) {
		if t.After(now) && (earliest.IsZero() || t.Before(earliest)) {
			earliest = t
		}
	}
	for _, s := range sts {
		if s.Disabled {
			disabled++
			continue
		}
		if s.Cooling {
			cooling++
			consider(s.Until)
			continue
		}
		bound++
		if t, ok := s.ModelCooling[model]; ok {
			consider(t)
		} else {
			modelAvail++
		}
	}
	if len(sts) == 0 {
		if noLoginChannel(rt.Kind) {
			writeOpenAIError(w, http.StatusServiceUnavailable, "no_healthy_account",
				fmt.Sprintf("渠道 %s 尚未就绪（虚拟账号未装配）：请重启程序", rt.Kind))
			return
		}
		writeOpenAIError(w, http.StatusServiceUnavailable, "no_healthy_account",
			fmt.Sprintf("渠道 %s 尚未绑定账号：请在面板「账号管理」中添加 %s 账号（或把模型改为已接入渠道，如 workbuddy/glm-5.2）",
				rt.Kind, rt.Kind))
		return
	}
	// 账号均健康、但请求模型在全部账号上都处于模型级限流冷却：
	// 明确告知解冻时间，避免误以为账号故障去重登（2026-09-23 全池 6004 事故的教训）。
	// 措辞「冷却」而不写「限流」：同一窗口也可能来自上游排队（ErrQueued 给「号×模型」
	// 打 30s 冷却，2026-10-20），写死「限流」会让用户以为被限速了。
	// 同时补 Retry-After：首次请求遇到全号排队时回的是 429 + Retry-After: 30，
	// 冷却窗口内的后续请求应当给同量级的重试信号，而不是让 agent 把 503 当"服务坏了"硬退避。
	if bound > 0 && modelAvail == 0 {
		if !earliest.IsZero() {
			w.Header().Set("Retry-After", formatRetryAfter(earliest))
		}
		writeOpenAIError(w, http.StatusServiceUnavailable, "no_healthy_account",
			fmt.Sprintf("渠道 %s 的 %d 个账号均健康，但模型 %s 已在全部账号上冷却（上游限流或排队）：最早约 %s 解冻（到点自动恢复，无需重新登录），也可先切换其他模型",
				rt.Kind, bound, model, formatUnfreeze(earliest)))
		return
	}
	if bound == 0 {
		// 匿名渠道没有「重新登录」这个概念，给出针对性提示（否则会误导用户去找登录入口）。
		hint := fmt.Sprintf("%s 账号需重新登录（日志会有 refresh token is invalid）", rt.Kind)
		if noLoginChannel(rt.Kind) {
			hint = "该渠道无需登录，稍后重试即可（若持续失败请查看日志）"
		}
		// 粘贴 Key 型渠道（cline）没有「重新登录」这个动作：Key 不过期也不轮换，
		// 被禁用只会是「Key 无效/已被删除」，唯一补救是换一把有数 Key 粘进来。
		// 照搬「需重新登录」会把用户引到一个不存在的入口（R41 同族的文案误导）。
		if keyPasteChannel(rt.Kind) {
			hint = fmt.Sprintf("请在面板粘贴一把有效的 %s API Key（sk_…，在 app.cline.bot → Account / API Keys 创建）", rt.Kind)
		}
		// 多数是限流冷却而非登录态问题：给出最早解冻时间，重登提示仅在无任何冷却时兜底。
		if cooling > 0 && !earliest.IsZero() {
			hint = fmt.Sprintf("最早约 %s 解冻（多为限流冷却，到点自动恢复；若长时间未恢复再检查登录态）", formatUnfreeze(earliest))
		}
		writeOpenAIError(w, http.StatusServiceUnavailable, "no_healthy_account",
			fmt.Sprintf("渠道 %s 的 %d 个账号当前全部不可用（禁用 %d / 冷却 %d）：可在面板查看原因；%s",
				rt.Kind, len(sts), disabled, cooling, hint))
		return
	}
	msg := fmt.Sprintf("渠道 %s 暂无可用账号（共 %d 个：禁用 %d / 冷却 %d；其余余额耗尽或出错）",
		rt.Kind, len(sts), disabled, cooling)
	if lastErr != nil {
		msg += ": " + lastErr.Error()
	}
	writeOpenAIError(w, http.StatusServiceUnavailable, "no_healthy_account", msg)
}

// formatUnfreeze 解冻时刻的可读格式：24h 内只报时刻（HH:MM），更远带日期。
// 零值返回占位文案（调用方一般已排除零值，防御性兜底）。
func formatUnfreeze(t time.Time) string {
	if t.IsZero() {
		return "稍后（请查看面板冷却原因）"
	}
	if time.Until(t) < 24*time.Hour {
		return t.Format("15:04")
	}
	return t.Format("2006-01-02 15:04")
}

// formatRetryAfter 把解冻时刻换算成整数秒（至少 1）。
// 用于 Retry-After 头：与首次全号排队时的 Retry-After: 30 同一量级信号。
func formatRetryAfter(until time.Time) string {
	d := time.Until(until)
	if d < time.Second {
		d = time.Second
	}
	return strconv.Itoa(int(d.Seconds() + 0.5))
}

// clearSSEHeaders 撤掉渠道 StreamCapture 预先写进 header 的 SSE 头。
// 排队/业务错误帧发现于**未写出任何字节**之时，此时撤掉这些头，后续才能干净地
// 写回 JSON 错误（否则客户端会按 text/event-stream 解析一个 JSON 体）。
func clearSSEHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Del("Content-Type")
	h.Del("Cache-Control")
	h.Del("Connection")
	h.Del("X-Accel-Buffering")
}

// queuedBody 构造「全号排队」的出口错误体：OpenAI 错误信封 + 排队元数据。
// 客户端/agent 读 code=model_queued 即知"不是渠道挂了，是模型拥塞，等 retry_after 再试"。
func queuedBody(q *provider.Queued) []byte {
	payload, _ := json.Marshal(map[string]any{"error": map[string]any{
		"message":             q.Error(),
		"type":                "upstream_error",
		"code":                "model_queued",
		"retry_after_seconds": int(q.Cooldown().Seconds()),
		"queue_count":         q.QueueCount,
		"wait_seconds":        q.WaitSeconds,
	}})
	return payload
}

// noLoginChannel 报告渠道是否「无登录概念」（不存在凭证文件、也无重登入口）。
// 用于把「去面板重新登录」这类引导文案限定在真正适用的渠道上，
// 避免匿名通道（oczen）被误导去找一个不存在的登录按钮。
func noLoginChannel(k provider.Kind) bool { return k == provider.Oczen }

// keyPasteChannel 报告渠道凭据是否「由用户从官方站点自行创建后粘贴进来」（而非登录编排取得）。
// 这类渠道的引导文案必须指向「粘贴新 Key」而不能说「重新登录」：
// cline 的官方 API Key 不过期、不轮换，被禁用只会是 Key 本身无效/被删。
func keyPasteChannel(k provider.Kind) bool { return k == provider.Cline }

func (h *Handler) runtimeForModel(model string) (*Runtime, string, error) {
	// 解析与 provider.PublicModelID 同源：既接受 `<渠道>/<上游ID>`，也接受上游 ID 自带命名空间的
	// 直通形态（`cline-free/*`）——后者首段不是渠道名，必须整串当上游模型名（决议 R59）。
	kind, upstream, ok := provider.SplitModelID(model)
	if !ok {
		return nil, "", fmt.Errorf("model must use explicit prefix: workbuddy/<model> / workbuddyai/<model> / traework/<model> / qoder/<model> / qodercn/<model> / qodercom/<model> / qwenwork/<model> / glm/<model> / oczen/<model>；Cline 免费池直接用上游 ID（cline-free/<model>）")
	}
	rt := h.getRuntime(kind)
	if rt == nil || rt.Pool == nil || rt.Upstream == nil {
		return nil, "", fmt.Errorf("provider %q is not configured", kind)
	}
	if len(rt.Pool.List()) == 0 {
		return nil, "", fmt.Errorf("provider %q has no account", kind)
	}
	return rt, upstream, nil
}

// usageTokens 从 OpenAI usage 对象提 prompt/completion tokens；
// 缺失/异常时返回 (0,0,"none")，上游正常时 src="upstream"。
// 兼容 Anthropic 字段名（input_tokens/output_tokens）——traework 的 SOLO token_usage
// 可能带非 OpenAI 字段，做一次别名兼容更稳妥。
func usageTokens(u map[string]any) (pt, ct int64, src string) {
	if u == nil {
		return 0, 0, "none"
	}
	pt = numField(u, "prompt_tokens", "input_tokens")
	ct = numField(u, "completion_tokens", "output_tokens")
	if pt == 0 && ct == 0 {
		// 有 usage 对象但无有效字段：按缺失处理（不算失败）
		return 0, 0, "none"
	}
	return pt, ct, "upstream"
}

// numField 取 usage 里首个存在且可转数值的字段。
func numField(u map[string]any, keys ...string) int64 {
	for _, k := range keys {
		if v, ok := u[k].(float64); ok {
			return int64(v)
		}
	}
	return 0
}

// ledgerModelOf 把客户端模型 ID 归一为流水里的模型名（= 上游模型名）。
// 与 provider.UpstreamModelOf 同源：新旧写法（cline-free/x 与 cline/cline-free/x）
// 必须落同一行，否则同一模型会在用量榜上裂成两行；裸名原样返回。
func ledgerModelOf(clientModel string) string { return provider.UpstreamModelOf(clientModel) }

// hardCooldown 返回本次 402 硬冷却时长：装配层注入策略时按其计算
// （当前：截到下一个每日发奖窗口 + 缓冲），否则退回固定 HardCooldown。
func (h *Handler) hardCooldown() time.Duration {
	if h.cfg.HardCooldownFor != nil {
		if d := h.cfg.HardCooldownFor(time.Now()); d > 0 {
			return d
		}
	}
	return h.cfg.HardCooldown
}

// modelHasCapacity 报告 rt 渠道此刻是否有账号能承载 model。
//
// 一次 Pool.List() 得出答案，口径与 no_healthy_account 的「模型全冷」分支一致：
// 跳过禁用/整号冷却的账号后，看是否还有账号不在该模型的模型级冷却中
// （pool.statusOf 已剔掉过期条目，此处再比一次到期时间属防御）。
//
// 注意本函数对「整渠道全灭」（无任何健康账号）同样返回 false——
// 这正是降级链该顶上的两种形态（模型全冷 / 整渠道全灭），调用方不得
// 再额外要求「渠道内有健康账号」才降级（R54，PR #127 修正的旧判据）。
func modelHasCapacity(rt *Runtime, model string) bool {
	now := time.Now()
	for _, s := range rt.Pool.List() {
		if s.Disabled || s.Cooling || s.SessionDead {
			continue
		}
		if t, ok := s.ModelCooling[model]; ok && t.After(now) {
			continue
		}
		return true
	}
	return false
}

// fallbackWorthy 报告「轮转耗尽后是否值得就地换模型」：
// ErrHardCredit（积分耗尽）与 ErrSoftRate（模型饱和 14003/6004）都是
// 「该模型在本渠道确实顶不住」，换号已无解；其余错误维持原样透传。
func fallbackWorthy(kind provider.ErrKind) bool {
	return kind == provider.ErrHardCredit || kind == provider.ErrSoftRate
}

// pickModelFallback 模型降级链解析：请求模型在本渠道已无账号可承载时
// （两种形态——①「模型全冷」：渠道内有健康账号，但该模型在全部账号上处于
// 模型级限流冷却；②「整渠道全灭」：渠道内已无任何健康账号，含全部禁用与
// pool 的「多模型接连限流升级整号冷却」）时，按规则顺序（规则间按配置顺序、
// 链内按 To 顺序）找第一个有容量的备胎模型全路径 ID；无规则/无可用备胎返回空串。
// 备胎允许跨渠道（To 为 "channel/model" 全路径，经 runtimeForModel 解析）——
// 整渠道全灭时正需要跨渠道备胎顶上，而非直接 503。
//
// 第二返回值 primaryAvail = 「原模型此刻有可用账号」，与降级与否无关，只给恢复探针用：
// 旧实现「未降级就算恢复」会把两种情形谎报成已恢复——① 原模型仍全冷但备胎也没容量，
// ② 整渠道无健康账号。仅面板事件记账受影响，但谎报会令「持续时长」失真。
// 未配置规则时不做探测（守住「正常路由零开销」）：此时不会新增事件，
// 代价是删规则后残留的进行中事件不会自动关闭（环形 200 条自然淘汰，重启即清）。
func (h *Handler) pickModelFallback(rt *Runtime, model string, skipSameChannel bool) (string, bool) {
	h.fbMu.RLock()
	rules := h.fallbacks
	h.fbMu.RUnlock()
	if len(rules) == 0 {
		return "", false
	}
	if modelHasCapacity(rt, model) {
		return "", true // 未全冷：走原路由，并告知探针「容量已在」
	}
	// 未全冷之外（模型全冷 / 整渠道全灭）都继续往下遍历规则找备胎；
	// 链路里落在同渠道的备胎会被 modelHasCapacity 自然跳过。
	for _, rule := range rules {
		// 规则里的 from 与请求模型都要按同一套 ID 解析（R59：cline 的 `cline-free/x`
		// 与旧写法 `cline/cline-free/x` 必须都能命中同一条规则）。
		rk, rUp, rok := provider.SplitModelID(rule.From)
		if !rok || rk != rt.Kind || rUp != model {
			continue
		}
		for _, to := range rule.To {
			to = strings.TrimSpace(to)
			if to == "" {
				continue
			}
			rt2, m2, err := h.runtimeForModel(to)
			if err != nil || rt2 == nil {
				continue
			}
			// 请求内重入只跨渠道：同渠道兄弟模型走同一批账号，本轮 429 若是账号级
			// 限流，再打一遍必然二次撞墙，还可能把模型级冷却升级成整号冷却。
			if skipSameChannel && rt2.Kind == rt.Kind {
				continue
			}
			if modelHasCapacity(rt2, m2) {
				return to, false
			}
		}
	}
	return "", false
}

// usageCredit 从 usage 对象取上游下发的单次积分（WorkBuddy 系会回；
// TraeWork 系 token_usage 帧无此字段 → 0，引擎侧按渠道余额差值分摊估算）。
func usageCredit(u map[string]any) float64 {
	if v, ok := u["credit"].(float64); ok {
		return v
	}
	return 0
}

// statWriter 记录首字节写出时刻（TTFB 口径：客户端等到的第一个响应字节，
// 含状态行/响应头——WriteHeader/Write/Flush 三者先到先记），并顺带按秒统计
// 写出的帧数（流式吞吐滑动窗口的唯一数据源）。
type statWriter struct {
	http.ResponseWriter
	start   time.Time
	ttfbMs  int64
	written bool
	// chunks unix 秒 -> 该秒写出的非空 Write 次数。
	// 一次 SSE 帧 = 一次 Write（streamCore/各渠道 Stream 都是逐帧 Write），
	// 故这是「token 投递按秒分布」的代理量：token 精确值只有末帧 usage 才有，
	// 完成后按本表占比把 completion token 摊到各秒（见 stats.AddTput）。
	chunks map[int64]int
}

func (sw *statWriter) noteFirstByte() {
	if !sw.written {
		sw.written = true
		sw.ttfbMs = time.Since(sw.start).Milliseconds()
	}
}

func (sw *statWriter) WriteHeader(code int) {
	sw.noteFirstByte()
	sw.ResponseWriter.WriteHeader(code)
}

func (sw *statWriter) Write(p []byte) (int, error) {
	sw.noteFirstByte()
	// 空写不计帧：JSON 空帧与心跳不该算成一次 token 投递。
	if len(p) > 0 {
		if sw.chunks == nil {
			sw.chunks = map[int64]int{}
		}
		sw.chunks[time.Now().Unix()]++
	}
	return sw.ResponseWriter.Write(p)
}

// Flush 透传给内层 ResponseWriter（流式 SSE 依赖；首帧 flush 也算首字节时机）。
func (sw *statWriter) Flush() {
	sw.noteFirstByte()
	if f, ok := sw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// rewriteModel 改写发往上游的请求体：修补工具轮的空 content（见
// normalizeToolTurnContent），并把 model 覆盖为路由后的真实模型名。
func rewriteModel(body []byte, model string) ([]byte, error) {
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, err
	}
	normalizeToolTurnContent(obj)
	obj["model"] = model
	return json.Marshal(obj)
}

// applyEffort 思考强度档位注入收口：未传且命中面板配置（lookupEffort 精确未命中回退
// 通配 `*`）时填入 reasoning_effort；键已存在（任意值含 null，客户端显式意图）不碰；
// 未配置（空 map，未配置 = 常态）零开销直通。注入失败不中断——原样返回旧 body，
// 让上游给出权威结果（同模型降级链「仅触发才干活」哲学，也与 rewriteModel 失败
// 处理同套路）。
func (h *Handler) applyEffort(body []byte, model string) []byte {
	h.efMu.RLock()
	ef, ok := lookupEffort(h.efforts, model)
	h.efMu.RUnlock()
	if !ok {
		return body
	}
	nb, changed, err := injectEffortField(body, ef)
	if err != nil {
		log.Printf("effort 注入失败 %s: %v", model, err)
		return body
	}
	if changed {
		log.Printf("effort inject: %s -> %s", model, ef)
		return nb
	}
	return body
}

// lookupEffort 思考强度映射查询：精确命中优先，未命中回退 `*` 全局默认；皆无 = 不注入。
// 空 map / 空模型名一律未命中（调用方无需再加前置判断）。
func lookupEffort(efforts map[string]string, model string) (string, bool) {
	if len(efforts) == 0 || model == "" {
		return "", false
	}
	if ef, ok := efforts[model]; ok {
		return ef, true
	}
	ef, ok := efforts["*"]
	return ef, ok
}

// injectEffortField 思考强度档位注入：请求体顶层**无** reasoning_effort 键时填入配置
// 档位。整体 map 解析 → 增键 → Marshal，保留其余全部字段；顶层键已存在（任意值含
// null——客户端显式意图）不碰，返回 changed=false。失败返回 error，调用方保持原样
// 转发（绝不因注入失败中断请求）。
func injectEffortField(body []byte, ef string) (nb []byte, changed bool, err error) {
	var obj map[string]any
	if err = json.Unmarshal(body, &obj); err != nil {
		return nil, false, err
	}
	if obj == nil {
		return nil, false, errors.New("body 不是 JSON 对象")
	}
	if _, ok := obj["reasoning_effort"]; ok {
		return nil, false, nil
	}
	obj["reasoning_effort"] = ef
	nb, err = json.Marshal(obj)
	if err != nil {
		return nil, false, err
	}
	return nb, true, nil
}

// normalizeToolTurnContent 把「content 为 null 或缺失」的 assistant / tool 消息补成空串。
//
// 上游（实测 qoder/deepseek-flash，2026-09-24）要求带 tool_calls 的 assistant
// 消息必须携带**字符串** content，null 或字段缺失会让它整请求拒答，并且报一个
// 完全误导的错：
//
//	Messages with role 'tool' must be a response to a preceding message with 'tool_calls'
//
// 实测矩阵（同一份客户端真实请求，只改这一处）：
//
//	assistant.content = null  → 200 + provider_error 帧（空流）
//	assistant.content = ""    → 正常出流
//	content 字段缺失          → 200 + provider_error 帧（空流）
//
// 危害在于**中毒进历史**：客户端在「模型只回工具调用、没输出正文」时会把该
// assistant 消息的 content 落成 null，之后这一轮永远留在 messages 里，于是该
// 会话的每一发请求都被上游拒（重启客户端也不恢复，只能新建会话）。
//
// 放宽到 tool 角色一并处理：工具返回空内容时客户端同样可能给 null，上游对工具
// 轮是同一套校验。
//
// 2026-10-11 追加（traecode/SOLO 实测）：**普通 assistant 消息**（无 tool_calls）
// content 缺失同样会被整请求拒答，错误是 SOLO 流内 event:error 的
// `4001 the param is invalid`。成因是 CodeBuddy 客户端在「思考中途被打断」时，
// 会把半截思考存成 `{"role":"assistant","reasoning":"…"}`（无 content、无
// tool_calls）；此后该会话每轮重放都带上这条空壳，于是每发必拒（同「中毒进
// 历史」）。重放对照坐实：原样 → 0.6s 即 4001；删掉该条或补 content:"" → 均
// 正常出流。故 assistant 一律补空串，不再以 tool_calls 为前提。
func normalizeToolTurnContent(obj map[string]any) {
	msgs, _ := obj["messages"].([]any)
	for _, raw := range msgs {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		switch role {
		case "assistant", "tool":
		default:
			continue
		}
		if c, exists := m["content"]; !exists || c == nil {
			m["content"] = ""
		}
	}
}

// ChannelModels 返回每个渠道当前生效的模型列表，与 /v1/models 同源
// （含动态拉取与静态兜底），只包含已接入账号的渠道。
// 供管理端（费率面板）复用，保证「模型列表」与「模型费率」基于同一份清单。
// 注意：会触发上游网络请求（fetchRuntimeModels），费控面板场景用 CachedChannelModels 避免阻塞。
func (h *Handler) ChannelModels() map[provider.Kind][]provider.ModelInfo {
	ks := h.runtimeKinds()
	out := make(map[provider.Kind][]provider.ModelInfo, len(ks))
	for _, k := range ks {
		rt := h.getRuntime(k)
		if rt == nil || rt.Pool == nil || len(rt.Pool.List()) == 0 {
			continue
		}
		infos := h.fetchRuntimeModels(rt)
		if len(infos) == 0 {
			infos = rt.StaticModels
		}
		out[k] = infos
	}
	return out
}

// CachedChannelModels 返回各渠道生效的模型列表，仅用内存缓存/静态兜底，不触发上游网络请求。
// 供费控面板等需要即时返回的场景使用（后台刷新比用户点面板快）。
func (h *Handler) CachedChannelModels() map[provider.Kind][]provider.ModelInfo {
	ks := h.runtimeKinds()
	out := make(map[provider.Kind][]provider.ModelInfo, len(ks))
	for _, k := range ks {
		rt := h.getRuntime(k)
		if rt == nil || rt.Pool == nil || len(rt.Pool.List()) == 0 {
			continue
		}
		// 取缓存：优先「上次成功拉取」的动态表，**哪怕已过 TTL**（issue #40）。
		// 过期数据比空数据好——尤其 qodercn/qodercom 没有静态兜底表，
		// 若在这里回退 StaticModels(nil)，整个渠道分组会从面板消失。
		// 陈旧性由后台 StartPricingAutoRefresh（30min）收敛，TTL 只决定
		// 下次是否重新拉取，不决定「要不要展示」。
		rt.mu.RLock()
		models := rt.models
		rt.mu.RUnlock()
		if len(models) > 0 {
			out[k] = models
			continue
		}
		out[k] = rt.StaticModels
	}
	return out
}

// InvalidateModels 清空各渠道的动态模型缓存，使下次读取重新拉取上游。
// 新增账号后调用：否则新渠道/新模型要等 TTL 到期才出现。
func (h *Handler) InvalidateModels() {
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = nil
	dynamicModelsCache.fetched = time.Time{}
	dynamicModelsCache.lastFail = time.Time{}
	dynamicModelsCache.Unlock()
	for _, k := range h.runtimeKinds() {
		rt := h.getRuntime(k)
		if rt == nil {
			continue
		}
		rt.mu.Lock()
		rt.models = nil
		rt.fetched = time.Time{}
		rt.lastFail = time.Time{}
		rt.mu.Unlock()
	}
}

func (h *Handler) runtimeKinds() []provider.Kind {
	h.runtimesMu.RLock()
	customCopy := make(map[provider.Kind]bool, len(h.customRts))
	for k := range h.customRts {
		customCopy[k] = true
	}
	h.runtimesMu.RUnlock()

	ks := make([]provider.Kind, 0, len(h.cfg.Runtimes)+len(customCopy))
	seen := map[provider.Kind]bool{}
	for k := range h.cfg.Runtimes {
		ks = append(ks, k)
		seen[k] = true
	}
	for k := range customCopy {
		if !seen[k] {
			ks = append(ks, k)
		}
	}
	sort.Slice(ks, func(i, j int) bool { return ks[i] < ks[j] })
	return ks
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

// DefaultMaxRequestBody 请求体默认上限（128MiB）。
//
// 沿革：8MiB → 32MiB（issue #30，多模态大图 base64 后易超限）→ 128MiB（issue #176）。
// 提不动的原因不是「图大」，而是**无状态客户端每轮重放整段历史**：Codex 的一个会话
// 累积 12 张 2048px 截图（33.01MiB base64，文本仅 0.43MiB），请求体 33.44MiB 直接撞
// 32MiB 硬限回 413，会话报废。gateway 侧另有 `imageURLBlock` 在转发前把图缩到 1568px
// / JPEG（同 12 张 → 约 2.9MiB），所以上游实际收到的仍很小；此处上限只需容纳
// **客户端原始体**。仍可经 config.json 的 `server.max_request_body_mb` 调整。
const DefaultMaxRequestBody = 128 << 20

// MaxRequestBody 当前生效的请求体上限。默认 DefaultMaxRequestBody，
// 启动时按配置覆盖（见 NewHandler）。保留为包级变量是为兼容既有测试与调用方。
var MaxRequestBody int64 = DefaultMaxRequestBody

// ReadBodyLimited 读取请求体：超过 MaxRequestBody 时回 413 并返回错误。
// 用 LimitReader(max+1) 多读 1 字节以区分「恰好 max」与「超限」。
func ReadBodyLimited(r *http.Request) ([]byte, error) {
	limit := MaxRequestBody
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		_ = r.Body.Close()
		return nil, tooLargeError(limit)
	}
	return raw, nil
}

// errTooLarge 超限哨兵（调用方用 errors.Is 判定后回 413）。
var errTooLarge = errors.New("request body too large")

// IsBodyTooLarge 供 gateway 层判定「入站请求体超限」（跨包无法引用未导出哨兵）。
func IsBodyTooLarge(err error) bool { return errors.Is(err, errTooLarge) }

// tooLargeError 构造超限错误：包住哨兵以便 errors.Is 命中，文案带实际上限。
// MiB 数字由生效上限推导，避免改上限后文案不同步。
func tooLargeError(limit int64) error {
	return fmt.Errorf("%w: exceeds limit of %d bytes (%d MiB); please reduce request size",
		errTooLarge, limit, limit>>20)
}

func writeOpenAIError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"message": msg, "type": "api_error", "code": code}})
}

// transparentError 上游错误原文透传：status+body 原样写回，不包装。
func transparentError(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// softRateResetMaxCap 解析出的重置时长上限：上游时间戳异常（如错给一年后）时不至于把号冻死。
const softRateResetMaxCap = 24 * time.Hour

// softRateCooldown 从限流响应体提取真实重置时间，冷却到该时刻（而非固定 60s）。
// 命中形态：WorkBuddy 6004「...将在 2026-09-23 14:47:19 UTC+8 重置...」——该类限流
// 按重置点解封，60s 软冷却过期后账号会被反复选中反复 429。解析失败/时长为非正值时
// 回退默认 SoftCooldown。时间戳按 UTC+8 墙钟解析，与到期字段口径一致（AGENTS §6.18）。
// 已知形态「2026-09-23 14:47:19」可能带「UTC+8」后缀，解析前剥掉。
func (h *Handler) softRateCooldown(body string) time.Duration {
	ts, ok := softRateResetTs(body)
	if !ok {
		return h.cfg.SoftCooldown
	}
	d := time.Until(ts)
	if d <= 0 {
		return h.cfg.SoftCooldown
	}
	if d > softRateResetMaxCap {
		d = softRateResetMaxCap
	}
	return d
}

// clientRetryAfter 透传给客户端的 Retry-After 秒数。
//
// 优先用上游响应体里的重置时间戳（与 softRateCooldown 同一判据，不重复实现）；
// 未命中返回 ok=false，调用方回退 60s（见调用点注释的实测理由）。
func clientRetryAfter(body []byte) (string, bool) {
	ts, ok := softRateResetTs(string(body))
	if !ok {
		return "", false
	}
	d := time.Until(ts)
	if d < time.Second {
		d = time.Second
	}
	return strconv.Itoa(int(d.Seconds() + 0.5)), true
}

// softRateResetTs 提取限流响应体中的重置时间戳（UTC+8 墙钟）；未命中返回 false。
// 命中形态：国内版「...将在 2026-09-23 14:47:19 UTC+8 重置...」；国际版
// workbuddyai 6004「...usage will reset at 2026-10-14 12:00:00 UTC+8, ...」。
func softRateResetTs(body string) (time.Time, bool) {
	if ts, ok := softRateResetAt(body, "将在 ", " 重置"); ok {
		return ts, true
	}
	return softRateResetAt(body, "will reset at ", ",")
}

// softRateResetAt 定位 marker 之后、endMarker 之前的时间戳并按 UTC+8 墙钟解析。
func softRateResetAt(body, marker, endMarker string) (time.Time, bool) {
	i := strings.Index(body, marker)
	if i < 0 {
		return time.Time{}, false
	}
	rest := body[i+len(marker):]
	end := strings.Index(rest, endMarker)
	if end < 0 {
		return time.Time{}, false
	}
	s := strings.TrimSpace(rest[:end])
	// 「UTC+8」是时区说明而非时间一部分（layout 无法解析），剥掉
	if suffix := " UTC+8"; strings.HasSuffix(s, suffix) {
		s = strings.TrimSuffix(s, suffix)
	}
	const layout = "2006-01-02 15:04:05"
	loc := time.FixedZone("UTC+8", 8*3600)
	reset, err := time.ParseInLocation(layout, s, loc)
	if err != nil {
		return time.Time{}, false
	}
	return reset, true
}

// truncateBody 错误日志/聚合 lastErr 用的响应体摘要。
func truncateBody(body []byte) string {
	const max = 200
	s := string(body)
	if len(s) > max {
		return s[:max]
	}
	return s
}

// isNetworkError 报告 err 是否属于「本机网络/DNS/链路」故障（与账号凭据无关）。
//
// 判据来源：refresh 失败路径必须把这类错误与「refresh token 失效」区分开——
// 前者换号必撞同一面墙（同渠道所有号打同一个 host），罚号等于让一次网络抖动
// 把整池账号冷却 10 分钟；后者才该走账号级处置（SessionDead/冷却）。
// net.Error 覆盖超时；其余按下层错误文本识别（Go 的 url.Error 文案稳定）。
func isNetworkError(err error) bool {
	if err == nil {
		return false
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	s := err.Error()
	for _, m := range []string{"dial tcp", "no such host", "connection refused",
		"connection reset", "i/o timeout", "timeout awaiting response headers", "network is unreachable"} {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

func WorkBuddyStaticModels() []provider.ModelInfo {
	return append([]provider.ModelInfo{}, workbuddyStaticModels...)
}
func TraeWorkStaticModels() []provider.ModelInfo {
	return append([]provider.ModelInfo{}, traeworkStaticModels...)
}
func TraeCodeStaticModels() []provider.ModelInfo {
	return append([]provider.ModelInfo{}, traecodeStaticModels...)
}

// WorkBuddyAIStaticModels 国际版静态模型表实际定义在 internal/workbuddyai 包，
// 由 cmd 直接引用 workbuddyai.StaticModels()，此处不再重复。
