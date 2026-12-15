// Package app 业务编排层：HTTP 管理 API + 托盘动作 + 登录编排 + 日志。
// 由 daemon 入口（cmd/wild-work）装配，替代旧版 wails 绑定层。
package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"wild-work/internal/auth"
	"wild-work/internal/backuplink"
	"wild-work/internal/cline"
	"wild-work/internal/config"
	"wild-work/internal/custom"
	"wild-work/internal/doubao"
	"wild-work/internal/ledger"
	"wild-work/internal/lingxi"
	"wild-work/internal/login"
	logindoubao "wild-work/internal/login_doubao"
	"wild-work/internal/login_glm"
	loginlingxi "wild-work/internal/login_lingxi"
	loginqoder "wild-work/internal/login_qoder"
	loginqodercn "wild-work/internal/login_qodercn"
	loginqodercom "wild-work/internal/login_qodercom"
	loginqwenwork "wild-work/internal/login_qwenwork"
	loginraccoon "wild-work/internal/login_raccoon"
	logintrae "wild-work/internal/login_trae"
	"wild-work/internal/login_wbai"
	"wild-work/internal/loopguard"
	"wild-work/internal/oczen"
	"wild-work/internal/platform"
	"wild-work/internal/pool"
	"wild-work/internal/provider"
	"wild-work/internal/qoder"
	"wild-work/internal/qodercn"
	"wild-work/internal/qodercom"
	"wild-work/internal/qwenwork"
	"wild-work/internal/raccoon"
	"wild-work/internal/scheduler"
	"wild-work/internal/server"
	// 别名 statsEngine：/api/usage handler 内有同名局部变量 stats（遮蔽包名）
	statsEngine "wild-work/internal/stats"
	"wild-work/internal/systray"
)

// Version 版本号（面板标题栏与「关于」弹窗直接展示，须与已对齐的上游版本一致）。
//
// 2026-11-17 修正：在 v2.11.6 基础上摘取 v2.11.7 的 QoderCN 到期，并新增
// 豆包（doubao）与 WPS 灵犀（lingxi）两个内建渠道（移植上游 v2.12.0 对应包）。
// 2026-11-23：摘取 v2.13.0 的三条通用修复（请求级 4xx 日志、刷新失败标 stale、
// 关闭期间费率刷新守卫），版本号 2.12.0 → 2.12.1；不整体对齐 v2.13.0。
// 2026-12-01：摘取 v2.14.1 的两条（悬空 tool_call 自动修补 R173、qodercn 积分包
// 到期刷新 fdf18469），版本号 2.12.1 → 2.12.2；不引入 zcode/ChatGPT/ModelScope。
const Version = "2.13.0"

const (
	loginTimeout   = 5 * time.Minute
	loginPollEvery = 2 * time.Second
)

// loginTimeoutFor 返回该渠道登录轮询的等待上限。
// 灵犀的 CDP 等待上限是 10 分钟（login_lingxi.PollTimeout），通用 5 分钟会先到、
// 把还在等用户登录的浏览器连同流程一起关掉（R97 同款教训）。
func loginTimeoutFor(k provider.Kind) time.Duration {
	if k == provider.Lingxi {
		return loginlingxi.PollTimeout()
	}
	return loginTimeout
}

// Runtime 一个渠道的运行时资源。
type Runtime struct {
	Kind      provider.Kind
	Pool      *pool.Pool
	Upstream  provider.Upstream
	Scheduler *scheduler.Scheduler
	// Alias 标记「与另一渠道共用账号池」的别名渠道（目前只有 TraeCode 共用 TraeWork 的 trPool）。
	// 别名渠道只是模型/费率与上游 function 不同的第二张脸，账号体系完全相同，
	// 因此不得参与任何「按账号」的聚合与反查——否则同一批账号会被计入两次，
	// 且 map 无序遍历下账号级操作可能落到别名渠道的 upstream 上（用错 function）。
	// 其模型/费率抓取路径（RefreshPricing）不受此限制，费率表仍需分列两个渠道。
	Alias bool

	// Custom 标记该渠道为用户自定义 OpenAI 兼容第三方渠道（R66）。
	Custom bool
}

// ownAccounts 报告该 runtime 是否自有账号池（即是否应参与账号级聚合与反查）。
func ownAccounts(rt *Runtime) bool {
	return rt != nil && rt.Pool != nil && !rt.Alias
}

// Options 构建 App 的依赖。
type Options struct {
	ConfigPath string
	Config     *config.Config
	Runtimes   map[provider.Kind]*Runtime
	Handler    *server.Handler
	// Ledger 流水记账器（main 装配时创建，与 scheduler 共用同一实例）；nil 时 App 自建。
	Ledger *ledger.Ledger
}

// App 应用编排。
type App struct {
	cfgPath string
	cfg     *config.Config
	// runtimes 渠道运行时表。启动时装配完成，此后仅在「面板保存自定义渠道」时
	// 经 UpdateCustomRuntimes 增删（R66）——这是唯一一处 post-init 写。
	// 读写一律经 runtimesMu 保护：后台统计喂入器（30s ticker）与 /api/state 轮询
	// 都会遍历此表，若不加锁，与保存操作重叠时即 Go 的
	// `fatal error: concurrent map read and map write`（不可 recover，daemon 直接死）。
	runtimes   map[provider.Kind]*Runtime
	runtimesMu sync.RWMutex
	handler    *server.Handler // 内层（保留强类型，用于 SetAPIKey/ChannelModels 等）
	httpRoot   http.Handler    // 对外暴露的根 handler，可能为外层兼容层 mux（见 SetRootHandler）

	mu         sync.Mutex // 保护 httpSrv / cfg 修改
	httpSrv    *http.Server
	listenAddr string // 当前监听地址；同地址重复 serve 直接复用，避免自撞端口
	// closed 关闭后置位：后台 goroutine（如 FeesInfo 触发的费率刷新）不得再落盘，
	// 否则会与测试的临时目录清理、以及进程退出抢跑，留下写了一半的文件。
	closed atomic.Bool

	// refreshDone RefreshAll 的收尾信号（关闭时 Close 要等它落地）。
	// 值可以是 nil（没有在跑的刷新），Close 对它做一次普通的 nil 判断即可。
	refreshDone chan struct{}

	muLogin      sync.Mutex
	loginBusy    bool
	loginCtx     context.Context
	loginCancel  context.CancelFunc
	loginClient  *http.Client
	loginStateFP string
	loginKind    provider.Kind
	// loginErr 上一次登录流程的终态错误（成功/取消/超时为空串）。
	// 面板的登录轮询只看 login_busy 就宣告「登录完成」，于是失败也会显示成功——
	// 必须把真实结果带出去（否则用户只看到「登录完成」但账号没加进来）。
	loginErr  string
	pricingFP string

	// 智谱清言自动登录会话（独立于通用 OAuth 登录流程：
	// 它不轮询 state 文件，而是经 CDP 从浏览器 Cookie 捕获凭据）。
	muGLMLogin sync.Mutex
	glmLogin   *loginglm.AutoSession

	// 豆包扫码登录会话（独立于通用 OAuth/ CDP 登录流程：服务端纯 HTTP 申请二维码
	// 并轮询扫码状态，与部署环境无关）。
	muDoubaoLogin sync.Mutex
	doubaoLogin   *logindoubao.QRSession

	// raccoonBrowser 小浣熊「接管本机浏览器」登录会话（见 StartRaccoonBrowserLogin；
	// 与网页版拉起浏览器的 login_raccoon 包级会话互斥，同一时刻只允许一条）。
	muRaccoonBrowser sync.Mutex
	raccoonBrowser   *loginraccoon.WebSession

	// auth 管理面板会话（cookie）；详见 session.go
	auth *authState

	logFile *os.File

	// compatSyncer 面板保存 compat 后同步给外层兼容层（热更新路由表）。
	// 由 main.go 注入；nil 时仅写配置不热更（下次启动生效）。
	compatSyncer func(defaultChannel string, maxTokensCap int, modelMap map[string]string)

	// oczenSyncer 面板保存 oczen key 后写入渠道 client（热更新凭证）。
	// 由 main.go 注入；nil 时仅写配置不热更。
	oczenSyncer func(key string)

	// fbSyncer 面板保存模型降级链后推给 server.Handler（热更新降级路由）。
	// 由 main.go 注入；nil 时仅写配置不热更。
	fbSyncer func(rules []config.ModelFallbackRule)

	// efSyncer 面板保存思考强度映射后推给 server.Handler（热更新注入表）。
	// 由 main.go 注入；nil 时仅写配置不热更。
	efSyncer func(efforts map[string]string)

	// repairSyncer 面板保存「悬空 tool_call 修补」开关后推给 server.Handler（热生效）。
	// 由 main.go 注入；nil 时仅写配置不热更（重启后由 Config 初始值生效）。
	repairSyncer func(on bool)

	// customSyncer 面板保存自定义渠道后热更新（R66）。
	// 由 main.go 注入；nil 时仅写配置不热更。
	customSyncer func(channels []custom.ChannelConfig)

	refreshMu  sync.Mutex // 防并发刷新积分
	refreshing bool

	// ledger 用量/积分双流水（data/ledger/）；锦上添花统计，nil = 未启用
	ledger     *ledger.Ledger
	ledgerStop chan struct{}
	// ledgerDone 在 AutoFlush goroutine **真正退出**时关闭。
	//
	// 只关 ledgerStop 不够：AutoFlush 收到 stop 后还要跑一次 l.Flush() 才 return，
	// 而 Close 紧接着就关句柄 —— 两者无同步 ⇒ goroutine 可能在 Close 返回后仍往
	// 目录里写，撞上 t.TempDir() 清理（实测 1/3 概率
	// "RemoveAll cleanup: directory is not empty"，见 TestCustomChannelKeyRevealEndpoint）。
	// 故 Close 必须等这个 done 通道，而不是发完 stop 就走。
	ledgerDone chan struct{}

	// stats 运行统计引擎（data/stats.json）：面板「运行统计」tab 的数据面，
	// 数据注入全部进程内直调（见 internal/stats 包注释与 AGENTS.md R13）；nil = 未启用
	stats     *statsEngine.Stats
	statsStop chan struct{}

	pricingMu      sync.Mutex
	pricingCache   []provider.ModelPricing // 本地缓存
	pricingFetched time.Time
	pricingErr     string // 最近一次拉取错误
	pricingBusy    bool   // 防并发刷新（启动刷新与面板触发可能重叠）
}

// New 构建 App 并接管全局日志（写文件 + 环形缓冲）。
func New(opts Options) (*App, error) {
	a := &App{
		cfgPath:  opts.ConfigPath,
		cfg:      opts.Config,
		runtimes: opts.Runtimes,
		handler:  opts.Handler,
		auth:     newAuthState(),
	}
	a.loginStateFP = filepath.Join(filepath.Dir(opts.Config.StateFile), "login-state.json")
	a.pricingFP = filepath.Join(filepath.Dir(opts.Config.StateFile), "pricing-cache.json")

	// 用量/积分双流水（data/ledger/）：优先复用 main 装配的实例
	if opts.Ledger != nil {
		a.ledger = opts.Ledger
	} else if lg, err := ledger.New(filepath.Join(filepath.Dir(opts.Config.StateFile), "ledger")); err == nil {
		a.ledger = lg
	} else {
		log.Printf("ledger init failed（统计功能不可用）: %v", err)
	}
	if a.ledger != nil {
		a.ledgerStop = make(chan struct{})
		a.ledgerDone = make(chan struct{})
		go func() {
			defer close(a.ledgerDone)
			a.ledger.AutoFlush(a.ledgerStop)
		}()
	}

	// 运行统计引擎（data/stats.json）：初始化失败不致命——端点回 disabled、插桩/喂入全判 nil
	if st, err := statsEngine.New(filepath.Dir(opts.Config.StateFile), log.Printf); err == nil {
		a.stats = st
		a.statsStop = make(chan struct{})
		go st.RunFlusher(a.statsStop)
	} else {
		log.Printf("stats init failed（运行统计不可用）: %v", err)
	}

	// 日志文件 data/app.log
	logFP := filepath.Join(filepath.Dir(opts.Config.StateFile), "app.log")
	if err := os.MkdirAll(filepath.Dir(logFP), 0o755); err == nil {
		f, err := os.OpenFile(logFP, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err == nil {
			a.logFile = f
		}
	}
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	log.SetOutput(&logWriter{app: a})
	a.loadPricingCache()
	a.healRaccoonProtocol()
	// Loomy 凭据历史估算 expiresAt 归一化（无 refresh 端点时短期值只会触发必失败刷新）。
	a.healLoomyExpiry()
	return a, nil
}

// stateDir 数据目录（loginStateFP / pricingFP 都在这里）。
func (a *App) stateDir() string { return filepath.Dir(a.cfg.StateFile) }

// healRaccoonProtocol 启动自愈：小浣熊授权登录会在 data/ 留一份注册表备份，
// 正常结束时会自行删除。若启动时它还在，说明上次登录中途退出/崩溃/被强杀，
// 此时立刻把 office-raccoon 注册表恢复原状，避免协议长期指向本程序。
func (a *App) healRaccoonProtocol() {
	dir := a.stateDir()
	if !raccoon.HasPendingHijack(dir) {
		return
	}
	restored, err := raccoon.RestoreProtocol(raccoon.BackupPath(dir))
	switch {
	case err != nil:
		log.Printf("启动自愈：小浣熊协议注册表恢复失败：%v（可手动检查 HKCU\\%s）", err, raccoon.ProtocolKeyPath)
	case restored:
		log.Printf("启动自愈：检测到上次登录残留的协议注册改写，已恢复 %s 注册表", raccoon.ProtocolScheme)
	default:
		log.Printf("启动自愈：残留备份存在但注册表已被官方客户端重写，仅清理备份文件")
	}
	_ = raccoon.ClearCallback(dir)
}

// waitRefresh 等在跑的 RefreshAll 收尾（没有在跑就立即返回）。
//
// 为什么必须等：刷新链路会往回写 pool 快照 / ledger / stats，并在写的过程中
// **重新创建 data 目录**。Close 若不等它，进程退出（或测试里的 TempDir 清理）
// 会与后台 goroutine 抢同一批文件句柄——Windows 上表现为
// `RemoveAll cleanup: ... directory is not empty` / `The process cannot access the file`，
// 面板侧则可能留下一个半截的 state.json。
// timeout 是有界的：上游可能卡在超时里，退出路径不能无限挂。
func (a *App) waitRefresh(timeout time.Duration) {
	a.refreshMu.Lock()
	done := a.refreshDone
	a.refreshMu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(timeout):
		log.Printf("退出前等待积分刷新超时（%s）：后台刷新仍在写 data 文件", timeout)
	}
}

// Close 关闭日志文件。
func (a *App) Close() {
	a.closed.Store(true)
	// 第一件事：等正在跑的积分刷新收尾。closed 标志已在上方置位，堵住
	// 「go RefreshAll() 还没被调度，Close 已经跑完」这个窗口——那个 goroutine
	// 一旦还真跑起来，会在已关闭的目录上重新建出 data/ledger。
	a.waitRefresh(5 * time.Second)
	// 停 ledger 自动落盘：先发 stop，再**等 goroutine 真正退出**，最后才关句柄。
	// AutoFlush 收到 stop 后还要跑一次 Flush 才 return；不等它就会出现
	// 「Close 已返回、goroutine 仍在往目录写」⇒ t.TempDir 清理撞车（实测 1/3）。
	if a.ledgerStop != nil {
		select {
		case <-a.ledgerStop:
		default:
			close(a.ledgerStop)
		}
	}
	if a.ledgerDone != nil {
		select {
		case <-a.ledgerDone:
		case <-time.After(5 * time.Second):
			log.Printf("退出前等待 ledger 落盘超时（5s）：后台仍可能写 data/ledger")
		}
	}
	if a.ledger != nil {
		a.ledger.Close()
	}
	// 停统计引擎并同步冲刷：RunFlusher 的 stop 分支是异步收尾，
	// 进程退出路径必须 FlushNow 兜底（os.Exit 抢跑会丢最后几秒快照）
	if a.statsStop != nil {
		select {
		case <-a.statsStop:
		default:
			close(a.statsStop)
		}
	}
	if a.stats != nil {
		a.stats.FlushNow()
	}
	if a.logFile != nil {
		_ = a.logFile.Close()
		a.logFile = nil
	}
}

// Ledger 返回流水记账器（未启用时 nil；供 main 装配传给 server handler）。
func (a *App) Ledger() *ledger.Ledger { return a.ledger }

// Stats 返回运行统计引擎（未启用时 nil；供 main 装配传给 server handler 插桩）。
func (a *App) Stats() *statsEngine.Stats { return a.stats }

func (a *App) runtime(kind provider.Kind) *Runtime {
	a.runtimesMu.RLock()
	defer a.runtimesMu.RUnlock()
	if a.runtimes == nil {
		return nil
	}
	return a.runtimes[kind]
}

// runtimesSnapshot 返回运行时表的浅拷贝（调用方据此遍历，期间不受热更新影响）。
// 热更新只增删 map 键、不修改 Runtime 本体，故拷贝元素指针安全。
func (a *App) runtimesSnapshot() []*Runtime {
	a.runtimesMu.RLock()
	defer a.runtimesMu.RUnlock()
	out := make([]*Runtime, 0, len(a.runtimes))
	for _, rt := range a.runtimes {
		out = append(out, rt)
	}
	return out
}

func (a *App) firstRuntime() *Runtime {
	// oczen 排在末位：它无调度器活动，不应成为「签到时间/下次签到」的展示来源。
	// 顺序即展示优先级：新渠道追加在 Oczen 之前（Oczen 恒末位）。
	for _, k := range []provider.Kind{provider.WorkBuddy, provider.WorkBuddyAI, provider.TraeWork, provider.Qoder, provider.QoderCN, provider.QoderCOM, provider.QwenWork, provider.GLM, provider.MonkeyCode, provider.Raccoon, provider.Loomy, provider.Lingxi, provider.Doubao, provider.Oczen} {
		if rt := a.runtime(k); rt != nil {
			return rt
		}
	}
	return nil
}

func (a *App) totalAccounts() int {
	n := 0
	for _, rt := range a.runtimesSnapshot() {
		if ownAccounts(rt) {
			n += len(rt.Pool.List())
		}
	}
	return n
}

func (a *App) allStatuses() []pool.Status {
	out := []pool.Status{}
	for _, rt := range a.runtimesSnapshot() {
		if ownAccounts(rt) {
			out = append(out, rt.Pool.List()...)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UID < out[j].UID })
	return out
}

// channelDisplayRank 渠道展示名次（索引即排序键），从 provider.ChannelDisplayOrder 派生 ——
// 与前端 CH_LABEL / CH_SUMMARY_ORDER、面板按钮序、费率 tab 序全部同源（R142）。
var channelDisplayRank = func() map[provider.Kind]int {
	m := make(map[provider.Kind]int, len(provider.ChannelDisplayOrder))
	for i, k := range provider.ChannelDisplayOrder {
		m[k] = i
	}
	return m
}()

// channelSortKey 面板渠道展示排序键（R142）：
//   - tier 0 = 内建渠道，按**显示名的 UTF-8 字节序**（rank 即 ChannelDisplayOrder 下标）；
//   - tier 1 = 自定义渠道 / 未登记渠道，**硬编码钉在最末**，组内按渠道标识字节序，
//     保证同一批自定义渠道每次渲染顺序一致（不依赖入参顺序）。
//
// 旧 Qoder 已从界面下线（代码与路由保留）：它仍是内建渠道、有显示名，故落在「Q」位置，
// 存量账号不再被特殊钉到最末——统一规则不为单个已下线渠道开例外。
type channelSortKey struct {
	tier int
	rank int
	name string
}

func channelSortKeyOf(k provider.Kind) channelSortKey {
	if r, ok := channelDisplayRank[k]; ok {
		return channelSortKey{tier: 0, rank: r}
	}
	return channelSortKey{tier: 1, name: k.String()}
}

func (a channelSortKey) less(b channelSortKey) bool {
	if a.tier != b.tier {
		return a.tier < b.tier
	}
	if a.tier == 0 {
		return a.rank < b.rank
	}
	return a.name < b.name
}

// feeChannelOrder 「模型列表和费率」面板的渠道分组顺序。
// 与面板账号卡片/汇总条同序（R142：按渠道显示名字节序），旧 Qoder 已下线故不列
// （buildFeesChannels 也会跳过它）。原先「Oczen 置首位」的特例被统一规则取代。
var feeChannelOrder = func() []provider.Kind {
	out := make([]provider.Kind, 0, len(provider.ChannelDisplayOrder))
	for _, k := range provider.ChannelDisplayOrder {
		if k == provider.Qoder {
			continue
		}
		out = append(out, k)
	}
	return out
}()

// sortChannelsByOrder 按展示序稳定排序渠道条目（泛型，复用于各展示处）。
func sortChannelsByOrder[T any](items []T, kindOf func(T) provider.Kind) {
	sort.SliceStable(items, func(i, j int) bool {
		return channelSortKeyOf(kindOf(items[i])).less(channelSortKeyOf(kindOf(items[j])))
	})
}

// creditsNAKind 判定该渠道的「积分」概念是否不适用（面板显示「不适用」而不是 0）。
//
// 两种成因不同，但 UI 处理一致：
//   - oczen：匆名通道，根本没有账号/余额概念；
//   - cline：上游**确无余额端点**（/credits /usage /billing /quota /me 等 12 个候选实测全 404），
//     属于「查不到」。把这种情况显示成 0 会被误读成「额度已用光」，故同样走 NA。
//   - 自定义渠道（R66）：无积分与额度接口，同样走 NA。
func (a *App) creditsNAKind(group string) bool {
	if group == provider.Oczen.String() || group == provider.Cline.String() {
		return true
	}
	return a.isCustomChannel(group)
}

// manualCallbackKind 报告该渠道的授权回调是否**写死回环地址**，因而需要一条
// 「粘贴回调地址」的人工兜底（浏览器与网关不同机时自动回调到不了网关）。
// 单一来源：/api/login/start 的 manual_callback 与 /api/login/callback 的白名单都调它。
func manualCallbackKind(kind provider.Kind) bool {
	switch kind {
	case provider.TraeWork, provider.TraeCode:
		return true
	}
	return false
}

// untilTS 零值时间返回 0（否则 time.Time{}.Unix() 是负的巨大值，前端会算出荒谬时长）。
func untilTS(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// creditsUnitKind 该渠道额度计量单位（空 = 积分；"token" = Token 计数）。
// MonkeyCode 的每日额度以 token 计量，不能与积分相加或合计。
func (a *App) creditsUnitKind(group string) string {
	if group == provider.MonkeyCode.String() {
		return "token"
	}
	return ""
}

// isCustomChannel 报告该分组名是否是自定义渠道。先查运行时表（热更新后的权威态），
// 再回退查配置（供应器未装配/已停用的渠道）。
// 两把锁分开取：runtimesMu 只管运行时表，a.mu 只管 cfg——不可与外层已持 a.mu 的调用嵌套。
func (a *App) isCustomChannel(group string) bool {
	a.runtimesMu.RLock()
	rt := a.runtimes[provider.Kind(group)]
	a.runtimesMu.RUnlock()
	if rt != nil && rt.Custom {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, cc := range a.cfg.CustomChannels {
		if strings.EqualFold(cc.Name, group) {
			return true
		}
	}
	return false
}

// UpdateCustomRuntimes 热更新 app 持有的自定义渠道运行时（R66）。
// 只碰 runtimes 表（不读 cfg），故用 runtimesMu 而非 a.mu。
func (a *App) UpdateCustomRuntimes(customRts map[provider.Kind]*Runtime) {
	a.runtimesMu.Lock()
	defer a.runtimesMu.Unlock()
	for k, rt := range a.runtimes {
		if rt != nil && rt.Custom {
			delete(a.runtimes, k)
		}
	}
	for k, rt := range customRts {
		rt.Custom = true
		a.runtimes[k] = rt
	}
}

// SetCustomChannelsSyncer 注入自定义渠道热更新回调。
func (a *App) SetCustomChannelsSyncer(fn func(channels []custom.ChannelConfig)) {
	a.customSyncer = fn
}

// noExplicitCheckin 不支持显式签到（手动按钮）的渠道。
// WorkBuddy 国际版改为定时自动对话保活并领取日活奖励（详见 workbuddyai.DailyCheckin），
// 无需用户手动触发，故也不提供手动签到入口；
// 千问办公无签到活动且每日积分服务端被动发放，无需领取/保活。
// QoderCN/QoderCOM 已实现 campaigns 签到，支持手动按钮（上游同一套机制）。
// 智谱清言已实现 activity-api 每日签到，支持手动按钮。
// 小浣熊已实现 setting_info 触发每日积分落账（见 internal/raccoon/checkin.go，R65），支持手动按钮。
// MonkeyCode / Loomy 已实现签到（钱包 checkin / 宠物打工奖励），支持手动按钮。
// Cline 走官方 API Key：无签到活动、Key 不过期 ⇒ 既不需手动签到也不需保活。
// OpenCodeZen 匿名通道无账号概念，既无签到也无积分。
// noExplicitCheckin 不支持显式签到（手动按钮）的渠道。
// 自定义渠道无签到活动（R66）；内建名单固定，故抽成无状态的包级函数（可脱离 App 断言），
// 方法体仅补上「是否自定义渠道」这一动态判定。
func noExplicitCheckin(k provider.Kind) bool {
	return k == provider.WorkBuddyAI || k == provider.QwenWork || k == provider.Oczen || k == provider.Cline
}

func (a *App) noExplicitCheckinKind(k provider.Kind) bool {
	return noExplicitCheckin(k) || a.isCustomChannel(k.String())
}

// findRuntimeAuth 按 uid 反查账号归属的 runtime 与凭证。
// 跳过别名渠道，保证共用 pool 的账号（TraeWork/TraeCode）恒定归属主渠道，
// 账号级操作（刷积分/明细/删除/停用）不会在 map 无序遍历下用错 upstream client。
func (a *App) findRuntimeAuth(uid string) (*Runtime, *auth.Auth) {
	for _, rt := range a.runtimesSnapshot() {
		if !ownAccounts(rt) {
			continue
		}
		if au := rt.Pool.AuthByUID(uid); au != nil {
			return rt, au
		}
	}
	return nil, nil
}

func (a *App) checkinTimes() []string {
	if rt := a.firstRuntime(); rt != nil && rt.Scheduler != nil {
		return rt.Scheduler.CheckinTimes()
	}
	return nil
}

// expiringDays 面板「积分汇总·临期」的展示窗口（自然日，1/2/7）。
// 配置值是唯一真源；缺省/非法（老配置没读过 normalize）一律回退 1 天。
func (a *App) expiringDays() int {
	a.mu.Lock()
	d := a.cfg.Schedule.ExpiringDays
	a.mu.Unlock()
	if !config.IsExpiringDays(d) {
		return config.DefaultExpiringDays
	}
	return d
}

func (a *App) keepaliveHours() []int {
	if rt := a.firstRuntime(); rt != nil && rt.Scheduler != nil {
		return rt.Scheduler.KeepaliveHours()
	}
	return nil
}

func (a *App) nextFire() time.Time {
	if rt := a.firstRuntime(); rt != nil && rt.Scheduler != nil {
		return rt.Scheduler.NextFire()
	}
	return time.Time{}
}

// SetHandler 注入内层 HTTP handler（在 HandleAPI 注册后调用）。
func (a *App) SetHandler(h *server.Handler) {
	a.handler = h
	if a.httpRoot == nil {
		a.httpRoot = h
	}
}

// PanelAuthEnabled 管理面板是否启用密码鉴权（供启动提示使用）。
func (a *App) PanelAuthEnabled() bool { return a.panelAuthEnabled() }

// AdminPassIsWeak 管理员密码是否过弱（< 8 位）：仅用于启动告警，不阻断。
func (a *App) AdminPassIsWeak() bool {
	p := a.adminPass()
	return p != "" && len(p) < 8
}

// SetRootHandler 注入对外服务的根 handler（通常是「兼容层 mux + 内层 handler」的组合）。
// httpRoot 为 nil 时回退到内层 handler。
func (a *App) SetRootHandler(h http.Handler) { a.httpRoot = h }

// ---------------------------------------------------------------------------
// HTTP 服务
// ---------------------------------------------------------------------------

// serveHandler 返回实际对外服务的 handler（优先外层组合，其次内层）。
func (a *App) serveHandler() http.Handler {
	// 最外层统一加 Host 校验（未启用管理密码时只接受环回 Host，防 DNS rebinding
	// 读写面板）；挂在最外层而非只挂 /api/：面板静态页与 /v1/* 同样不该被跨站域名访问。
	if a.httpRoot != nil {
		return a.hostGuard(a.httpRoot)
	}
	if a.handler == nil { // 避免 typed-nil 接口导致 http.Server 请求时 panic
		return nil
	}
	return a.hostGuard(a.handler)
}

// StartServer 按当前配置启动 HTTP 服务。
func (a *App) StartServer() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.serveLocked(a.cfg.Listen.Addr())
}

// serveLocked 在 newAddr 上启动新服务并切换；调用方需持有 a.mu。
func (a *App) serveLocked(addr string) error {
	// 地址未变时直接复用现有 listener：否则「先 Listen 再 Shutdown 旧」在同端口上
	// 会撞自身（Only one usage of each socket address），导致面板保存映射/密钥时报 400。
	if a.httpSrv != nil && a.listenAddr == addr {
		return nil
	}
	// 先停旧服务再绑新地址：避免同端口切换时新旧 listener 短暂重叠报「端口被占用」。
	if old := a.httpSrv; old != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = old.Shutdown(shutdownCtx)
		cancel()
		a.httpSrv = nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           a.serveHandler(),
		ReadHeaderTimeout: 30 * time.Second,
	}
	a.httpSrv = srv
	a.listenAddr = addr
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("http serve %s: %v", addr, err)
		}
	}()
	return nil
}

// Stop 停止 HTTP 服务（退出时调用）。
func (a *App) Stop() {
	a.mu.Lock()
	srv := a.httpSrv
	a.httpSrv = nil
	a.listenAddr = ""
	a.mu.Unlock()
	if srv != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}
	a.Close()
}

// Quit 退出整个程序（Web UI“退出”按钮调用）。
func (a *App) Quit() {
	// 先摘托盘图标：回收发生在托盘消息循环里，放在停机之后会被 Close 关掉日志、
	// 也可能被 os.Exit 抢在前面，Windows 任务栏就会留下幽灵图标。
	systray.Quit(3 * time.Second)
	a.Stop()
	os.Exit(0)
}

// ---------------------------------------------------------------------------
// 账号操作
// ---------------------------------------------------------------------------

// StartLoginFor 发起指定渠道登录：workbuddy / workbuddyai / traework / qoder /
// qodercn / qodercom / qwenwork / lingxi（CDP）。豆包走独立的扫码登录弹层
// （StartDoubaoQRLogin + /api/login/doubao_qr*），不在本函数的编排范围内。
func (a *App) StartLoginFor(kind string) (string, error) {
	k := provider.Kind(strings.TrimSpace(kind))
	if k == "" {
		k = provider.WorkBuddy
	}
	switch k {
	case provider.WorkBuddy, provider.WorkBuddyAI, provider.TraeWork, provider.Qoder, provider.QoderCN, provider.QoderCOM, provider.QwenWork, provider.Lingxi:
		// 这些渠道已有登录编排
	case provider.Doubao:
		// 豆包走独立的「扫码登录」弹层（服务端申请二维码 + 轮询扫码状态），
		// 不复用通用 OAuth 流程；这里给出可行动提示。
		return "", errors.New("豆包请使用「扫码登录」弹层（或手工粘贴 Cookie）添加账号")
	case provider.MonkeyCode:
		// 导入型渠道：凭据来自本机已登录的官方客户端，上游没有可复现的 OAuth 流程。
		return "", fmt.Errorf("%s 渠道无需登录：请在面板点「从本机客户端导入」（复用本机已登录的官方客户端凭据）", k)
	case provider.Raccoon:
		// 小浣熊：网页版自动登录 —— 拉起独立 profile 的浏览器，用户在网页登录后
		// 经 CDP 捕获 Cookie 里的 refresh_token 并换取凭据（见 internal/login_raccoon/web.go）。
		// 面板同时保留「从本机客户端导入」作为替代路径。
	case provider.Loomy:
		// 导入型渠道：凭据来自本机已登录的官方客户端，上游没有可复现的 OAuth 流程。
		return "", fmt.Errorf("%s 渠道无需登录：请在面板点「从本机客户端导入」（复用本机已登录的官方客户端凭据）", k)
	case provider.Oczen:
		// 匿名通道无账号可登（凭证固定为 public，启动时已注入虚拟账号）
		return "", errors.New("OpenCodeZen 为匿名通道，无需也无法添加账号")
	case provider.GLM:
		// 智谱清言无编程式登录：凭据只能由用户从浏览器 Cookie 里取出后粘贴。
		// 故这里不发起轮询流程，只返回登录页地址；用户粘贴后走 SubmitGLMToken。
		return loginglm.LoginURL, nil
	default:
		return "", fmt.Errorf("unknown login provider %s", kind)
	}
	a.muLogin.Lock()
	if a.loginBusy {
		a.muLogin.Unlock()
		return "", errors.New("已有登录流程进行中，请先完成或取消")
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.loginCtx, a.loginCancel = ctx, cancel
	a.loginKind = k
	switch k {
	case provider.TraeWork:
		a.loginClient = logintrae.NewClient()
	case provider.Qoder:
		a.loginClient = loginqoder.NewClient()
	case provider.QoderCN:
		a.loginClient = loginqodercn.NewClient()
	case provider.QoderCOM:
		a.loginClient = loginqodercom.NewClient()
	case provider.WorkBuddyAI:
		a.loginClient = loginwbai.NewClient()
	case provider.QwenWork:
		a.loginClient = loginqwenwork.NewClient()
	case provider.Raccoon:
		// 网页版登录靠 CDP，不用 HTTP client；置 nil 即可（pollLogin 里也不再用它）。
	case provider.Lingxi:
		// 灵犀网页版登录同样靠 CDP 捕获 wps_sid，不用 HTTP client。
	default:
		a.loginClient = login.NewClient()
	}
	a.loginBusy = true
	a.loginErr = ""
	a.muLogin.Unlock()

	var authURL string
	var err error
	switch k {
	case provider.TraeWork:
		authURL, err = logintrae.Start(a.loginClient, a.loginStateFP)
	case provider.Qoder:
		authURL, err = loginqoder.Start(a.loginClient, a.loginStateFP)
	case provider.QoderCN:
		authURL, err = loginqodercn.Start(a.loginClient, a.loginStateFP)
	case provider.QoderCOM:
		authURL, err = loginqodercom.Start(a.loginClient, a.loginStateFP)
	case provider.WorkBuddyAI:
		authURL, err = loginwbai.Start(a.loginClient, a.loginStateFP)
	case provider.QwenWork:
		authURL, err = loginqwenwork.Start(a.loginClient, a.loginStateFP)
	case provider.Raccoon:
		// 网页版登录：拉起独立 profile 的浏览器并返回登录页地址（跨平台，无需注册表/客户端）。
		authURL, err = loginraccoon.Start()
	case provider.Lingxi:
		// 灵犀网页版登录：拉起独立 profile 的浏览器打开 WPS 官网，
		// 用户在网页登录后由 CDP 捕获 wps_sid 并验证（灵犀侧门禁）。
		authURL, err = loginlingxi.Start(nil, "")
	default:
		ep := login.EndpointsForRegion(a.cfg.Region)
		authURL, err = login.Start(a.loginClient, a.loginStateFP, ep)
		if err == nil {
			if resolved, rerr := login.ResolveAuthURL(a.loginClient, authURL, ep); rerr == nil && resolved != "" {
				authURL = resolved
			}
		}
	}
	if err != nil {
		a.finishLogin()
		return "", err
	}
	// 浏览器打开由前端 Web UI 通过 window.open() 完成
	go a.pollLogin(ctx)
	log.Printf("%s 登录流程已发起", k)
	return authURL, nil
}

// CancelLogin 取消当前登录流程。
func (a *App) CancelLogin() error {
	a.muLogin.Lock()
	cancel := a.loginCancel
	kind := a.loginKind
	a.muLogin.Unlock()
	if cancel == nil {
		return errors.New("没有进行中的登录")
	}
	cancel()
	_ = os.Remove(a.loginStateFP)
	// 千问办公登录附带本机回调 server，取消时一并关闭
	if kind == provider.QwenWork {
		loginqwenwork.Shutdown()
	}
	// 小浣熊网页版登录：取消时关闭浏览器（幂等；pollLogin 的 defer 还会再兜一次）
	if kind == provider.Raccoon {
		loginraccoon.Shutdown()
	}
	// 灵犀网页版登录：取消时关闭浏览器（幂等；pollLogin 的 defer 还会再兜一次）
	if kind == provider.Lingxi {
		loginlingxi.Shutdown()
	}
	log.Printf("登录已取消")
	return nil
}

// pollLogin 后台轮询登录结果，写日志。
func (a *App) pollLogin(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("login poll panic: %v", r)
		}
		// 小浣熊网页版登录：无论成功、失败、超时、取消还是 panic，
		// 都必须关闭独立 profile 的浏览器（Shutdown 幂等）。
		if a.loginKind == provider.Raccoon {
			loginraccoon.Shutdown()
		}
		if a.loginKind == provider.Lingxi {
			loginlingxi.Shutdown()
		}
		a.finishLogin()
	}()
	deadline := time.Now().Add(loginTimeoutFor(a.loginKind))
	log.Printf("登录流程已发起，等待浏览器完成…")
	t := time.NewTicker(loginPollEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Printf("登录已取消")
			a.setLoginError("登录已取消")
			return
		case <-t.C:
		}
		if time.Now().After(deadline) {
			log.Printf("登录超时，请重新发起")
			a.setLoginError("登录超时（未收到授权回调），请重新发起登录")
			return
		}
		if a.loginKind == provider.TraeWork {
			r, err := logintrae.Poll(a.loginClient, a.loginStateFP)
			if err == nil {
				a.completeTraeLogin(r)
				return
			}
			if !errors.Is(err, logintrae.ErrPending) {
				log.Printf("trae login poll failed: %v", err)
			}
			continue
		}
		if a.loginKind == provider.Qoder {
			r, err := loginqoder.Poll(a.loginClient, a.loginStateFP)
			if err == nil {
				a.completeQoderLogin(r)
				return
			}
			if !errors.Is(err, loginqoder.ErrPending) {
				log.Printf("qoder login poll failed: %v", err)
			}
			continue
		}
		if a.loginKind == provider.QoderCN {
			r, err := loginqodercn.Poll(a.loginClient, a.loginStateFP)
			if err == nil {
				a.completeQoderCNLogin(r)
				return
			}
			if !errors.Is(err, loginqodercn.ErrPending) {
				log.Printf("qodercn login poll failed: %v", err)
			}
			continue
		}
		if a.loginKind == provider.QoderCOM {
			r, err := loginqodercom.Poll(a.loginClient, a.loginStateFP)
			if err == nil {
				a.completeQoderCOMLogin(r)
				return
			}
			if !errors.Is(err, loginqodercom.ErrPending) {
				log.Printf("qodercom login poll failed: %v", err)
			}
			continue
		}
		if a.loginKind == provider.WorkBuddyAI {
			r, err := loginwbai.Poll(a.loginClient, a.loginStateFP)
			if err == nil {
				a.completeWbaiLogin(r)
				return
			}
			if !errors.Is(err, loginwbai.ErrPending) {
				log.Printf("workbuddyai login poll failed: %v", err)
			}
			continue
		}
		if a.loginKind == provider.QwenWork {
			r, err := loginqwenwork.Poll(a.loginClient, a.loginStateFP)
			if err == nil {
				a.completeQwenWorkLogin(r)
				return
			}
			if !errors.Is(err, loginqwenwork.ErrPending) {
				// 终态错误（绑定校验失败 / 流程过期 / state 丢失）：立即结束轮询，
				// 由 defer 关闭浏览器；继续轮询只会每 2s 重复报同一个错。
				log.Printf("qwenwork login poll failed: %v", err)
				a.setLoginError("登录失败：" + err.Error())
				return
			}
			continue
		}
		if a.loginKind == provider.Raccoon {
			r, err := loginraccoon.Poll()
			if err == nil {
				a.completeRaccoonLogin(r)
				return
			}
			if !errors.Is(err, loginraccoon.ErrPending) {
				// 终态错误（未捕获到账号 / 换取令牌失败 / 已取消）：立即结束轮询，
				// 由 defer 关闭浏览器；继续轮询只会重复报同一个错。
				log.Printf("raccoon login poll failed: %v", err)
				a.setLoginError("登录失败：" + err.Error())
				return
			}
			continue
		}
		if a.loginKind == provider.Lingxi {
			r, err := loginlingxi.Poll(nil, "")
			if err == nil {
				if cerr := a.completeLingxiLogin(r); cerr != nil {
					log.Printf("lingxi login persist failed: %v", cerr)
					a.setLoginError("登录失败：" + cerr.Error())
				}
				return
			}
			if !errors.Is(err, loginlingxi.ErrPending) {
				// 终态错误（未捕获到账号 / 灵犀侧未开通 / 已取消）：立即结束轮询，
				// 由 defer 关闭浏览器；继续轮询只会重复报同一个错。
				log.Printf("lingxi login poll failed: %v", err)
				a.setLoginError("登录失败：" + err.Error())
				return
			}
			continue
		}
		r, err := login.Poll(a.loginClient, a.loginStateFP, login.EndpointsForRegion(a.cfg.Region))
		if err == nil {
			a.completeLogin(r)
			return
		}
		if !errors.Is(err, login.ErrPending) {
			log.Printf("workbuddy login poll failed: %v", err)
		}
	}
}

// completeRaccoonLogin 小浣熊网页版登录成功：把捕获并换取的 token 落成本工具凭据。
// 凭据形态与「从本机客户端导入」完全一致（两者拿到的是同一个上游账号）：
// uid 取 access_token 的 JWT name claim，domain/apiHost 对齐 internal/raccoon 的调用前缀。
// access_token 约 1h，靠 refresh_token 续期；签到走 setting_info 触发每日积分落账
// （见 internal/raccoon/checkin.go），故登录后立即签到一次，让当日积分马上落账。
func (a *App) completeRaccoonLogin(r loginraccoon.Result) {
	uid, ok := a.persistRaccoonLogin(r)
	if !ok {
		return
	}
	a.finishLogin()
	_ = uid
}

// persistRaccoonLogin 小浣熊凭据落盘主体（completeRaccoonLogin / 授权链接粘贴路径 /
// 接管浏览器路径共用的唯一实现——三条登录路径拿到同一形态的凭据，落盘/重载/补签零差异）。
// 返回 (uid, 是否落盘成功)。调用方决定是否 finishLogin（通用流程要，浏览器自己的
// 状态接口路径不要）。
func (a *App) persistRaccoonLogin(r loginraccoon.Result) (string, bool) {
	// uid 提取统一走 raccoon.JWTUID：旧版 JWT 取 name，新版（2026-10-15 上游迁站后）
	// 标准 OIDC 无 name claim，回落 sub。与客户会话自愈、导入路径同源，避免多处各自漂移。
	uid := raccoon.JWTUID(r.AccessToken)
	if uid == "" {
		uid = "default"
	}
	expiresAt := r.ExpiresAt
	if expiresAt <= 0 {
		expiresAt = time.Now().Add(time.Hour).Unix() // 实测 access_token 寿命约 1h
	}
	log.Printf("raccoon 登录成功 uid=%s org=%s refresh_token=%t", uid, r.OfficeOrgName, r.RefreshToken != "")
	doc := authDoc{
		Auth: authSection{
			AccessToken:  r.AccessToken,
			RefreshToken: r.RefreshToken,
			ExpiresAt:    expiresAt,
			Domain:       "/api/web/llm/v2",
			ApiHost:      raccoon.MainSite,
		},
		Account: accountSection{
			UID:          uid,
			EnterpriseID: r.OfficeIdentity,
			Nickname:     uid,
		},
	}
	fp, err := a.writeAuthFile("raccoon", uid, doc)
	if err != nil {
		log.Printf("raccoon 登录保存凭证失败 uid=%s err=%v", uid, err)
		return "", false
	}
	log.Printf("raccoon 登录凭证已保存 uid=%s file=%s", uid, filepath.Base(fp))
	a.reloadAccounts()
	a.afterAccountAdded(provider.Raccoon)
	// 首次签到（与网页登录路径同源）：setting_info 触发当日每日积分落账，
	// 不签到的话新账号要等下一个签到时刻才会把当天该给的 300 分记上。
	a.safeGo(func() { a.firstCheckinRaccoon(uid) })
	return uid, true
}

// NewRaccoonAuthorizeLink 生成小浣熊「授权链接登录」的链接与 state（一次性）。
func (a *App) NewRaccoonAuthorizeLink() (string, string) {
	return loginraccoon.NewAuthorizeLink()
}

// SubmitRaccoonCallback 粘贴回调地址完成授权链接登录：state 校验 + code 兑换 + 落盘。
// 返回 (uid, error)。成功后前端刷新账号列表即可看到新号。
func (a *App) SubmitRaccoonCallback(rawCallback string) (string, error) {
	r, err := loginraccoon.ExchangeCallback(rawCallback)
	if err != nil {
		return "", err
	}
	uid, ok := a.persistRaccoonLogin(r)
	if !ok {
		return "", errors.New("凭据落盘失败，详见服务端日志")
	}
	return uid, nil
}

// RaccoonOnboardingStatus 小浣熊新手任务面板快照（只读本地台账，零上游；按 uid 分桶）。
func (a *App) RaccoonOnboardingStatus(uid string) raccoon.OnboardingStatus {
	return raccoon.OnboardingStatusOf(a.stateDir(), uid)
}

// ClaimRaccoonOnboarding 领取一条新手任务（幂等；granted=false 也算已落定）。
func (a *App) ClaimRaccoonOnboarding(uid, taskKey string) (map[string]any, error) {
	rt := a.runtime(provider.Raccoon)
	if rt == nil || rt.Pool == nil {
		return nil, errors.New("小浣熊渠道未就绪")
	}
	acct := rt.Pool.AuthByUID(uid)
	if acct == nil {
		return nil, fmt.Errorf("未找到小浣熊账号 %s", uid)
	}
	granted, points, row, err := raccoon.New().ClaimOnboardingTask(acct, taskKey, a.stateDir())
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"granted": granted,
		"points":  points,
		"task":    row,
	}, nil
}

// StartRaccoonBrowserLogin 小浣熊「接管本机浏览器」登录：经 CDP 连上
// login.comate_browser_cdp 指向的浏览器（用户日常浏览器，可在另一台机器上），
// 开一个小浣熊登录页标签，用户登录后自动捕获 xhx_token 并落盘。
// 适用场景：网关跑在无桌面环境（WSL/NAS/docker）而浏览器在用户日常机器上。
// 与 login_raccoon.Start（拉起网关机本地浏览器）共用包级会话判据，两者互斥。
func (a *App) StartRaccoonBrowserLogin() error {
	ep := strings.TrimSpace(a.cfg.Login.ComateBrowserCDP)
	if ep == "" {
		return errors.New("未启用「用本机浏览器登录」：请在 config.json 的 login.comate_browser_cdp 填写浏览器调试地址（如 http://127.0.0.1:9222）")
	}
	a.muRaccoonBrowser.Lock()
	defer a.muRaccoonBrowser.Unlock()
	if a.raccoonBrowser != nil {
		if st, _ := a.raccoonBrowser.Status(); st == "pending" {
			return errors.New("已有小浣熊浏览器登录进行中，请先完成登录或取消")
		}
	}
	sess, err := loginraccoon.StartBrowserLogin(ep, func(r loginraccoon.Result) {
		// 与 completeRaccoonLogin 同一落盘通道（校验+写文件+重载+补签），
		// 但不经 finishLogin（那条链属于 /api/login/start 的轮询编排，浏览器路径
		// 由自己的状态接口回传结果）。
		if _, ok := a.persistRaccoonLogin(r); ok {
			log.Printf("raccoon 浏览器登录完成")
		}
	})
	if err != nil {
		return err
	}
	// 完成后清引用，让下一次登录能立刻重入。
	go func() {
		for {
			time.Sleep(2 * time.Second)
			st, _ := sess.Status()
			if st != "pending" {
				a.muRaccoonBrowser.Lock()
				if a.raccoonBrowser == sess {
					a.raccoonBrowser = nil
				}
				a.muRaccoonBrowser.Unlock()
				return
			}
		}
	}()
	a.raccoonBrowser = sess
	return nil
}

// GetRaccoonBrowserLoginStatus 查询小浣熊浏览器登录状态（前端轮询）。
func (a *App) GetRaccoonBrowserLoginStatus() map[string]any {
	a.muRaccoonBrowser.Lock()
	sess := a.raccoonBrowser
	a.muRaccoonBrowser.Unlock()
	if sess == nil {
		return map[string]any{"state": "idle"}
	}
	st, serr := sess.Status()
	out := map[string]any{"state": st}
	if serr != nil {
		out["error"] = serr.Error()
	}
	if r, ok := sess.Result(); ok {
		uid := raccoon.JWTUID(r.AccessToken)
		out["uid"] = uid
		out["nickname"] = uid
	}
	return out
}

// CancelRaccoonBrowserLogin 取消小浣熊浏览器登录（attached 模式不关用户的浏览器）。
func (a *App) CancelRaccoonBrowserLogin() error {
	a.muRaccoonBrowser.Lock()
	sess := a.raccoonBrowser
	a.muRaccoonBrowser.Unlock()
	if sess == nil {
		return errors.New("没有进行中的小浣熊浏览器登录")
	}
	sess.Cancel()
	return nil
}

// firstCheckinRaccoon 新账号首次签到 + 积分兜底（幂等：已领过时上游返回空 popups）。
func (a *App) firstCheckinRaccoon(uid string) {
	rt := a.runtime(provider.Raccoon)
	if rt == nil || rt.Scheduler == nil {
		return
	}
	if res, err := rt.Scheduler.CheckinAccount(uid); err != nil {
		log.Printf("raccoon 新账号签到失败 %s: %v", uid, err)
	} else {
		log.Printf("raccoon 新账号签到完成 %s：%s", uid, res.Msg)
	}
	// 积分兜底：签到路径失败（余额查询失败/签到异常）时 pool 内 credits 仍为 0，
	// 独立刷一次保证新账号首屏正确（幂等：多刷无害）。
	if _, err := a.RefreshCredits(uid); err != nil {
		log.Printf("raccoon 新账号积分兜底失败 %s: %v", uid, err)
	}
}

// completeLingxiLogin CDP 自动登录（login_lingxi）成功后的收尾：入库。
//
// 与其它 CDP 渠道的 complete*Login 同构；落盘走 persistLingxiAccount，
// 与粘贴路径 SubmitLingxiSID 完全一致，避免两条路径写出不同格式的凭据。
func (a *App) completeLingxiLogin(r loginlingxi.Result) error {
	warn, err := a.persistLingxiAccount(r.SID, r.UID)
	if err != nil {
		// persist 内部（SaveAtomic 失败）已带「保存 Lingxi 凭据失败」前缀，这里不再重复包装。
		return err
	}
	// 日志零 token（不变量 2）：只打 uid，绝不打完整 sid。
	log.Printf("lingxi 账号已添加（自动登录）uid=%s 同账号告警=%v", r.UID, warn != "")
	// 首次签到：让当日智点马上落账（与 raccoon/doubao 登录后补签同思路）。
	a.safeGo(func() { a.firstCheckinLingxi(r.UID) })
	return nil
}

// SubmitLingxiSID 提交用户粘贴的 wps_sid Cookie（灵犀渠道）：验证 → 落盘 → 重载账号池。
//
// 验证走 GET plans 端点（零智点消耗），且能在验证阶段就发现「灵犀侧未开通」——
// 同一个 wps_sid 在 comate 与灵犀是两道独立门禁，提前拦在这里可避免入库一个
// 必然空目录的账号。
func (a *App) SubmitLingxiSID(sid string) (string, string, error) {
	s := strings.TrimSpace(sid)
	if s == "" {
		return "", "", errors.New("wps_sid 不能为空")
	}
	uid, err := lingxi.ValidateSID(s)
	if err != nil {
		return "", "", err
	}
	warn, err := a.persistLingxiAccount(s, uid)
	if err != nil {
		return "", "", err
	}
	// 日志零 token（不变量 2）：只打 uid，绝不打完整 sid。
	log.Printf("lingxi 账号已添加（粘贴 wps_sid）uid=%s 同账号告警=%v", uid, warn != "")
	// 首次签到：让当日智点马上落账（与 CDP 自动登录路径同款）。
	a.safeGo(func() { a.firstCheckinLingxi(uid) })
	return uid, warn, nil
}

// persistLingxiAccount lingxi 账号入库的唯一路径：同账号检测 → 落盘 → 重载账号池。
// 返回同账号告警文案（空串=无告警）与入库错误。
func (a *App) persistLingxiAccount(sid string, uid string) (string, error) {
	// 同账号检测：与已入库 lingxi 账号的 sid 逐字比对（智点按 WPS 账号计）。
	warn := ""
	if existing, lerr := auth.LoadLingxiDir(a.cfg.AuthDir); lerr == nil {
		for _, e := range existing {
			if e.AccessTokenValue() == sid {
				warn = fmt.Sprintf("这个 wps_sid 与已添加的账号 %s 相同（智点按 WPS 账号计），"+
					"重复添加不会增加可用智点。请换一个 WPS 账号的 wps_sid。", e.UID)
				break
			}
		}
	}

	_ = os.MkdirAll(a.cfg.AuthDir, 0o755)
	nick := "WPS 账号"
	if len(uid) >= 6 {
		nick += " " + uid[len(uid)-6:]
	}
	la := &auth.Auth{
		Kind:        "lingxi",
		UID:         uid,
		Nickname:    nick,
		AccessToken: sid,
		// Cookie 无过期概念：ExpiresAt 必须远期，0 会让 NeedsRefresh 恒真（不变量 21 同款陷阱）。
		ExpiresAt: lingxi.FarFutureExpiry(),
		FilePath:  filepath.Join(a.cfg.AuthDir, "lingxi-"+uid+".json"),
	}
	if err := la.SaveAtomic(); err != nil {
		return "", fmt.Errorf("保存 Lingxi 凭据失败：%w", err)
	}
	a.reloadAccounts()
	a.afterAccountAdded(provider.Lingxi)
	return warn, nil
}

// firstCheckinLingxi 新账号首次签到（领智点；异步，失败只记日志不阻塞）。
func (a *App) firstCheckinLingxi(uid string) {
	rt := a.runtime(provider.Lingxi)
	if rt == nil || rt.Pool == nil {
		return
	}
	acct := rt.Pool.AuthByUID(uid)
	if acct == nil {
		return
	}
	rep, ok := rt.Upstream.(provider.CheckinReporter)
	if !ok {
		return
	}
	r, err := rep.DailyCheckinReport(acct)
	if err != nil {
		log.Printf("lingxi 首次签到失败 uid=%s err=%v", uid, err)
		return
	}
	log.Printf("lingxi 首次签到完成 uid=%s status=%s msg=%s", uid, r.Status, r.Msg)
}

// ---------- 豆包：扫码登录 ----------

// StartDoubaoQRLogin 发起豆包「扫码登录」：服务端向 passport 申请二维码，
// 面板用 <img> 显示，用户用豆包 App 扫码确认后服务端自己收 Cookie 并落盘。
//
// 为什么不像 raccoon 那样用 CDP 拉浏览器：CDP 只能拉起「运行 wild-work 的那台机器」
// 的浏览器，WSL / NAS / systemd 没有桌面时窗口永远弹不出来；豆包的扫码链路是纯 HTTP，
// 与部署环境无关（与 Comate 二维码登录同范式）。
func (a *App) StartDoubaoQRLogin() error {
	a.muDoubaoLogin.Lock()
	defer a.muDoubaoLogin.Unlock()
	if a.doubaoLogin != nil {
		switch a.doubaoLogin.State() {
		case logindoubao.StatePending, logindoubao.StateScanned:
			return errors.New("已有豆包扫码登录进行中，请在手机上完成确认，或先取消")
		}
	}
	sess, err := logindoubao.Start(func(r logindoubao.Result) error {
		_, _, werr := a.SubmitDoubaoCookie(r.Cookie)
		return werr
	})
	if err != nil {
		return err
	}
	a.doubaoLogin = sess
	return nil
}

// GetDoubaoQRLoginStatus 查询扫码登录状态。
func (a *App) GetDoubaoQRLoginStatus() map[string]any {
	a.muDoubaoLogin.Lock()
	sess := a.doubaoLogin
	a.muDoubaoLogin.Unlock()
	if sess == nil {
		return map[string]any{"state": "idle"}
	}
	return sess.Snapshot()
}

// CancelDoubaoQRLogin 取消扫码登录。
func (a *App) CancelDoubaoQRLogin() error {
	a.muDoubaoLogin.Lock()
	sess := a.doubaoLogin
	a.muDoubaoLogin.Unlock()
	if sess == nil {
		return errors.New("没有进行中的豆包登录")
	}
	sess.Cancel()
	return nil
}

// SubmitDoubaoCookie 校验并保存一份豆包登录 Cookie（扫码与手工粘贴共用）。
//
// 返回 (uid, warn, error)。校验判据是**额度接口能通**（doubao.VerifyCookie），
// 不是「Cookie 里有没有 sessionid」——后者可能拿到预登录凭据（R128 同款纪律）。
func (a *App) SubmitDoubaoCookie(raw string) (string, string, error) {
	cookie := doubao.NormalizeCookie(raw)
	if cookie == "" {
		return "", "", errors.New("Cookie 不能为空")
	}
	if doubao.SessionIDOf(cookie) == "" {
		return "", "", errors.New("Cookie 里没有 sessionid（请从豆包网页登录态里复制完整 Cookie）")
	}
	uid := doubao.UIDOfCookie(cookie)

	// 同账号检测：与已入库豆包账号的 uid 比对（uid 由 sessionid 派生，
	// 同一账号重复扫码会落到同一个 uid，提示而不重复入账）。
	warn := ""
	if existing, lerr := auth.LoadDoubaoDir(a.cfg.AuthDir); lerr == nil {
		for _, e := range existing {
			if e.UID == uid {
				warn = fmt.Sprintf("这个豆包账号（%s）已经添加过了，本次会用新 Cookie 更新它。", shortUID(uid))
				break
			}
		}
	}

	// 昵称优先保留用户改过的；上游没有可用的身份端点，故取不到就退回 uid 尾号，不编造。
	prevNick := ""
	if existing, lerr := auth.LoadDoubaoDir(a.cfg.AuthDir); lerr == nil {
		for _, e := range existing {
			if e.UID == uid {
				prevNick = e.Nickname
				break
			}
		}
	}
	nick := prevNick
	if strings.HasPrefix(nick, doubaoNickPrefix) || nick == "" {
		nick = doubaoNickname(uid)
	}

	if verr := doubao.VerifyCookie(cookie); verr != nil {
		return "", "", fmt.Errorf("豆包登录态校验未通过：%v", verr)
	}

	_ = os.MkdirAll(a.cfg.AuthDir, 0o755)
	// 设备指纹：每次登录生成**新**的一套（不复用旧身份的风控分），并随凭据持久化，
	// 保证同一账号每次请求是同一套设备。三个字段的形状上游会校验，
	// 不对直接回 710020202（2026-11-15 实测）。
	devID, webID, fp := doubao.GenerateDeviceParams()
	da := &auth.Auth{
		Kind:        "doubao",
		UID:         uid,
		Nickname:    nick,
		AccessToken: cookie,
		// Cookie 无过期概念：远期值，0 会让 NeedsRefresh 恒真（不变量 21 同款陷阱）。
		ExpiresAt: farFutureExpiry(),
		FilePath:  filepath.Join(a.cfg.AuthDir, "doubao-"+uid+".json"),
		Extra: map[string]string{
			doubao.ExtraCookie:   cookie,
			doubao.ExtraDeviceID: devID,
			doubao.ExtraWebID:    webID,
			doubao.ExtraFP:       fp,
		},
	}
	if err := da.SaveAtomic(); err != nil {
		return "", "", fmt.Errorf("保存豆包凭据失败：%w", err)
	}
	// 日志零 token（不变量 2）：只打 uid，绝不打 Cookie。
	log.Printf("doubao 账号已添加（扫码/粘贴）uid=%s", uid)
	a.reloadAccounts()
	a.afterAccountAdded(provider.Doubao)
	// 首次签到：让当日额度马上落账（与 raccoon/comate 登录后补签同思路）。
	a.safeGo(func() { a.firstCheckinDoubao(uid) })
	return uid, warn, nil
}

// farFutureExpiry 远期过期时间（Cookie 无过期概念；0 会让 NeedsRefresh 恒真）。
func farFutureExpiry() int64 { return time.Now().AddDate(80, 0, 0).Unix() }

// doubaoNickPrefix 占位昵称前缀。
const doubaoNickPrefix = "豆包账号"

// doubaoNickname 兜底昵称（uid 尾号 6 位）。
func doubaoNickname(uid string) string {
	if len(uid) <= 6 {
		return doubaoNickPrefix
	}
	return doubaoNickPrefix + " " + uid[len(uid)-6:]
}

// firstCheckinDoubao 登录后补一次签到（异步，失败只记日志不阻塞）。
func (a *App) firstCheckinDoubao(uid string) {
	rt := a.runtime(provider.Doubao)
	if rt == nil || rt.Pool == nil {
		return
	}
	acct := rt.Pool.AuthByUID(uid)
	if acct == nil {
		return
	}
	rep, ok := rt.Upstream.(provider.CheckinReporter)
	if !ok {
		return
	}
	r, err := rep.DailyCheckinReport(acct)
	if err != nil {
		log.Printf("doubao 首次签到失败 uid=%s err=%v", uid, err)
		return
	}
	log.Printf("doubao 首次签到完成 uid=%s status=%s msg=%s", uid, r.Status, r.Msg)
}

// completeLogin 登录成功：写 auth 文件、重载账号池，异步签到。
func (a *App) completeLogin(r login.Result) {
	log.Printf("workbuddy 登录成功 uid=%s nickname=%s expires_in=%d refresh_token=%t", r.UID, r.Nickname, r.ExpiresIn, r.RefreshToken != "")
	fp, err := login.SaveAuth(a.cfg.AuthDir, r)
	if err != nil {
		log.Printf("workbuddy 登录保存凭证失败 uid=%s err=%v", r.UID, err)
		return
	}
	log.Printf("workbuddy 登录凭证已保存 uid=%s file=%s", r.UID, filepath.Base(fp))
	a.reloadAccounts()
	a.finishLogin()
	a.afterAccountAdded(provider.WorkBuddy)
	a.safeGo(func() {
		rt := a.runtime(provider.WorkBuddy)
		if rt == nil || rt.Scheduler == nil {
			return
		}
		if res, err := rt.Scheduler.CheckinAccount(r.UID); err != nil {
			log.Printf("新账号签到失败 %s: %v", r.Nickname, err)
		} else {
			log.Printf("新账号签到完成 %s：%s", r.Nickname, res.Msg)
		}
		// 积分兑底：签到路径失败（余额查询失败/签到异常）时 pool 内 credits 仍为 0，
		// 独立刷一次保证新账号首屏正确（幂等：多刷无害）。
		if _, err := a.RefreshCredits(r.UID); err != nil {
			log.Printf("workbuddy 新账号积分兑底失败 %s: %v", r.Nickname, err)
		}
	})
}

// afterAccountAdded 新账号就绪后的统一收尾：刷新模型列表与费率。
// 原因：模型列表与费率都按「已接入账号」填充，新渠道/新账号加入后，
// 若不主动失效缓存，两处都要等 TTL（1h / 1h）才更新，面板上显示不完整。
// 故每个渠道登录成功后统一调用。
func (a *App) afterAccountAdded(kind provider.Kind) {
	// 1) 失效模型缓存后【必须】立即重建——否则其它渠道的模型缓存被误杀：
	//    InvalidateModels 清空的是【全部渠道】的缓存，而 RefreshPricing 只拉费率不拉模型，
	//    若只失效不重建，qodercn/qodercom 等无静态兑底渠道会从面板整组消失，
	//    直到下一个 30min ticker（生产 2026-09-28 实测：登录 qwenwork 后 qoder 双渠道消失 28min）。
	if a.handler != nil {
		a.handler.InvalidateModels()
		a.refreshChannelModels()
	}
	// 2) 立即刷新费率为后台任务，不阻塞登录流程
	a.safeGo(func() {
		a.RefreshPricing()
		log.Printf("account added platform=%s: models+pricing refreshed", kind)
	})
}

// completeWbaiLogin 国际版登录成功：写 auth 文件、重载账号池、异步拉取初始积分。
// 不触发签到（国际版无签到活动）；但必须拉一次余额，
// 否则新账号在面板上显示 0 积分，需用户手动点「刷新积分」才正确。
func (a *App) completeWbaiLogin(r loginwbai.Result) {
	log.Printf("workbuddyai 登录成功 uid=%s nickname=%s expires_in=%d refresh_token=%t",
		r.UID, r.Nickname, r.ExpiresIn, r.RefreshToken != "")
	if r.UID == "" {
		log.Printf("workbuddyai 登录失败：响应缺 uid")
		a.finishLogin()
		return
	}
	fp, err := loginwbai.SaveAuth(a.cfg.AuthDir, r)
	if err != nil {
		log.Printf("workbuddyai 登录保存凭证失败 uid=%s err=%v", r.UID, err)
		a.finishLogin()
		return
	}
	log.Printf("workbuddyai 登录凭证已保存 uid=%s file=%s", r.UID, filepath.Base(fp))
	a.reloadAccounts()
	a.finishLogin()
	a.afterAccountAdded(provider.WorkBuddyAI)
	// 新账号首次拉取余额（异步，不阻塞登录流程）
	a.safeGo(func() {
		if remain, err := a.RefreshCredits(r.UID); err != nil {
			log.Printf("workbuddyai 新账号积分获取失败 %s: %v", r.Nickname, err)
		} else {
			log.Printf("workbuddyai 新账号积分获取完成 %s: %d", r.Nickname, remain)
		}
	})
}

func (a *App) completeTraeLogin(r logintrae.Result) {
	log.Printf("traework 登录成功 uid=%s nickname=%s expires_at=%d refresh_token=%t", r.UID, r.Nickname, r.ExpiresAt, r.RefreshToken != "")
	fp, err := logintrae.SaveAuth(a.cfg.AuthDir, r)
	if err != nil {
		log.Printf("traework 登录保存凭证失败 uid=%s err=%v", r.UID, err)
		return
	}
	log.Printf("traework 登录凭证已保存 uid=%s file=%s", r.UID, filepath.Base(fp))
	a.reloadAccounts()
	a.finishLogin()
	a.afterAccountAdded(provider.TraeWork)
	a.safeGo(func() {
		rt := a.runtime(provider.TraeWork)
		if rt == nil || rt.Scheduler == nil {
			return
		}
		if res, err := rt.Scheduler.CheckinAccount(r.UID); err != nil {
			log.Printf("TraeWork 新账号签到失败 %s: %v", r.Nickname, err)
		} else {
			log.Printf("TraeWork 新账号签到完成 %s：%s", r.Nickname, res.Msg)
		}
		// 积分兑底（对齐 workbuddy）：签到路径失败时 pool 内 credits 仍为 0
		if _, err := a.RefreshCredits(r.UID); err != nil {
			log.Printf("TraeWork 新账号积分兑底失败 %s: %v", r.Nickname, err)
		}
	})
}

// completeQoderLogin 登录成功：生成机器指纹、写 auth 文件、重载账号池。
// Qoder 当前无签到活动，不做首次签到。
func (a *App) completeQoderLogin(r loginqoder.Result) {
	log.Printf("qoder 登录成功 uid=%s nickname=%s expires_in=%d refresh_token=%t", r.UID, r.Nickname, r.ExpiresIn, r.RefreshToken != "")
	au := &auth.Auth{Kind: "qoder", AccessToken: r.AccessToken, RefreshToken: r.RefreshToken, UID: r.UID, Nickname: r.Nickname}
	qoder.EnsureFingerprint(au)
	fp, err := loginqoder.SaveAuth(a.cfg.AuthDir, r, au.MachineID, au.MachineToken, au.MachineType)
	if err != nil {
		log.Printf("qoder 登录保存凭证失败 uid=%s err=%v", r.UID, err)
		return
	}
	log.Printf("qoder 登录凭证已保存 uid=%s file=%s", r.UID, filepath.Base(fp))
	a.reloadAccounts()
	a.finishLogin()
	a.afterAccountAdded(provider.Qoder)
	// 新账号首次拉取余额（对齐 workbuddyai/qwenwork：qoder 登录后无签到流程，
	// 不主动刷则面板显示 0 直到下个 auto-refresh 周期）
	a.safeGo(func() {
		if remain, err := a.RefreshCredits(r.UID); err != nil {
			log.Printf("qoder 新账号积分获取失败 %s: %v", r.Nickname, err)
		} else {
			log.Printf("qoder 新账号积分获取完成 %s: %d", r.Nickname, remain)
		}
	})
}

// completeQoderCNLogin 登录成功：生成机器指纹、写 auth 文件、重载账号池、首次签到。
func (a *App) completeQoderCNLogin(r loginqodercn.Result) {
	log.Printf("qodercn 登录成功 uid=%s nickname=%s expires_in=%d refresh_token=%t", r.UID, r.Nickname, r.ExpiresIn, r.RefreshToken != "")
	au := &auth.Auth{Kind: "qodercn", AccessToken: r.AccessToken, RefreshToken: r.RefreshToken, UID: r.UID, Nickname: r.Nickname}
	qodercn.EnsureFingerprint(au)
	fp, err := loginqodercn.SaveAuth(a.cfg.AuthDir, r, au.MachineID, au.MachineToken, au.MachineType)
	if err != nil {
		log.Printf("qodercn 登录保存凭证失败 uid=%s err=%v", r.UID, err)
		return
	}
	au.FilePath = fp // 回填落盘路径，后续 SaveAtomic（显示名回填）依赖它
	log.Printf("qodercn 登录凭证已保存 uid=%s file=%s", r.UID, filepath.Base(fp))
	a.reloadAccounts()
	a.finishLogin()
	a.afterAccountAdded(provider.QoderCN)
	// 新账号首次拉取余额 + 实测 userType + 回填显示名。
	// 设备流响应里无 nickname，显示名（邮箱/昵称）只能从 userinfo 拿：
	// 拉到后写回 au.Nickname 并 SaveAtomic 落盘，面板即显示真实用户名。
	a.safeGo(func() {
		if rt := a.runtime(provider.QoderCN); rt != nil {
			if cu, ok := rt.Upstream.(*qodercn.Client); ok {
				if name, _, err := cu.FetchUserInfo(au); err != nil {
					log.Printf("qodercn 新账号 userType 实测失败 %s: %v", r.UID, err)
				} else if name != "" && au.Nickname == "" {
					au.Nickname = name
					if err := au.SaveAtomic(); err != nil {
						log.Printf("qodercn 显示名回写失败 %s: %v", r.UID, err)
					} else {
						log.Printf("qodercn 显示名已回填 %s: %s", r.UID, name)
						a.reloadAccounts() // 池内 nickname 刷新，面板即时可见
					}
				}
			}
		}
		if remain, err := a.RefreshCredits(r.UID); err != nil {
			log.Printf("qodercn 新账号积分获取失败 %s: %v", r.Nickname, err)
		} else {
			log.Printf("qodercn 新账号积分获取完成 %s: %d", r.Nickname, remain)
		}
	})
}

// completeQoderCOMLogin 登录成功：生成机器指纹、写 auth 文件、重载账号池、首次签到（仅 campaigns）。
func (a *App) completeQoderCOMLogin(r loginqodercom.Result) {
	log.Printf("qodercom 登录成功 uid=%s nickname=%s expires_in=%d refresh_token=%t", r.UID, r.Nickname, r.ExpiresIn, r.RefreshToken != "")
	au := &auth.Auth{Kind: "qodercom", AccessToken: r.AccessToken, RefreshToken: r.RefreshToken, UID: r.UID, Nickname: r.Nickname}
	qodercom.EnsureFingerprint(au)
	fp, err := loginqodercom.SaveAuth(a.cfg.AuthDir, r, au.MachineID, au.MachineToken, au.MachineType)
	if err != nil {
		log.Printf("qodercom 登录保存凭证失败 uid=%s err=%v", r.UID, err)
		return
	}
	au.FilePath = fp // 回填落盘路径，后续 SaveAtomic（显示名回填）依赖它
	log.Printf("qodercom 登录凭证已保存 uid=%s file=%s", r.UID, filepath.Base(fp))
	a.reloadAccounts()
	a.finishLogin()
	a.afterAccountAdded(provider.QoderCOM)
	// 新账号首次拉取余额 + 实测 userType + 回填显示名。
	// 设备流响应里无 nickname，显示名（邮箱/昵称）只能从 userinfo 拿：
	// 拉到后写回 au.Nickname 并 SaveAtomic 落盘，面板即显示真实用户名。
	a.safeGo(func() {
		if rt := a.runtime(provider.QoderCOM); rt != nil {
			if cu, ok := rt.Upstream.(*qodercom.Client); ok {
				if name, _, err := cu.FetchUserInfo(au); err != nil {
					log.Printf("qodercom 新账号 userType 实测失败 %s: %v", r.UID, err)
				} else if name != "" && au.Nickname == "" {
					au.Nickname = name
					if err := au.SaveAtomic(); err != nil {
						log.Printf("qodercom 显示名回写失败 %s: %v", r.UID, err)
					} else {
						log.Printf("qodercom 显示名已回填 %s: %s", r.UID, name)
						a.reloadAccounts() // 池内 nickname 刷新，面板即时可见
					}
				}
			}
		}
		if remain, err := a.RefreshCredits(r.UID); err != nil {
			log.Printf("qodercom 新账号积分获取失败 %s: %v", r.Nickname, err)
		} else {
			log.Printf("qodercom 新账号积分获取完成 %s: %d", r.Nickname, remain)
		}
	})
}

// SubmitGLMToken 提交用户粘贴的智谱清言 refresh_token：验证 → 落盘 → 重载账号池。
//
// 这是智谱清言的**手工兜底**入口（自动路径见 StartGLMAutoLogin）。
// 返回保存后的 uid 供面板定位新账号。
func (a *App) SubmitGLMToken(refreshToken string) (string, error) {
	r, err := loginglm.ValidateAndSave(a.cfg.AuthDir, refreshToken)
	if err != nil {
		return "", err
	}
	log.Printf("glm 账号已添加（手工）uid=%s nickname=%s", r.UID, r.Nickname)
	a.reloadAccounts()
	a.afterAccountAdded(provider.GLM)
	return r.UID, nil
}

// SubmitClineKey 提交用户粘贴的 Cline 官方 API Key（sk_…）：验证 → 落盘 → 重载账号池。
//
// 验证只调 GET /api/v1/api-keys —— **零 token 消耗**，避免「添加账号即烧额度」。
// uid 取该端点中 key_prefix 与本 Key 相符那条的 apk- id（实测 key_prefix = Key 前 10 字符）。
//
// 第二个返回值是**告警**（非错误，账号照样保存）：官方配额字段名是 `…UsageCostUSDPerUser`，
// 即上限按 Cline **账号**计 ⇒ 同一账号的多把 Key 共享一份额度。
// 由于 api-keys 返回的是本账号**全部** Key，可据此发现「两把 Key 同属一个账号」并提醒
// 用户去注册独立账号，而不是误以为多 Key 等于多额度。
func (a *App) SubmitClineKey(apiKey string) (string, string, error) {
	key := strings.TrimSpace(apiKey)
	res, err := cline.ValidateKey(key)
	if err != nil {
		return "", "", err
	}

	// 同账号检测：新 Key 所在账号的 Key 列表 ∩ 已入库账号的 Key 前缀
	warn := ""
	if existing, lerr := auth.LoadClineDir(a.cfg.AuthDir); lerr == nil {
		family := append([]string{res.KeyPrefix}, res.SiblingKeys...)
		for _, e := range existing {
			p := e.AccessTokenValue()
			if len(p) > cline.KeyPrefixLen {
				p = p[:cline.KeyPrefixLen]
			}
			if p == "" {
				continue
			}
			for _, kp := range family {
				if kp == p {
					warn = fmt.Sprintf("这把 Key 与已添加的账号 %s 同属一个 Cline 账号，共享同一份额度"+
						"（官方按账号计），不会增加可用额度。请注册独立 Cline 账号并各自建 Key。", e.UID)
					break
				}
			}
			if warn != "" {
				break
			}
		}
	}

	name := res.AccountName
	if name == "" {
		name = "API Key " + res.KeyPrefix
	}
	_ = os.MkdirAll(a.cfg.AuthDir, 0o755)
	ca := &auth.Auth{
		Kind:        "cline",
		UID:         res.UID,
		Nickname:    name,
		AccessToken: key,
		// Key 无过期概念：ExpiresAt 必须远期，0 会让 NeedsRefresh 恒真（不变量 21 同款陷阱）
		ExpiresAt: cline.FarFutureExpiry(),
		FilePath:  filepath.Join(a.cfg.AuthDir, "cline-"+res.UID+".json"),
	}
	if err := ca.SaveAtomic(); err != nil {
		return "", "", fmt.Errorf("保存 Cline 凭据失败：%w", err)
	}
	// 日志零 token（不变量 2）：只打 uid 与展示名，绝不打完整 Key
	log.Printf("cline 账号已添加（粘贴 Key）uid=%s name=%s 同账号告警=%v", res.UID, name, warn != "")
	a.reloadAccounts()
	a.afterAccountAdded(provider.Cline)
	return res.UID, warn, nil
}

// StartGLMAutoLogin 发起智谱清言自动登录：拉起独立 profile 的浏览器，
// 用户在真实浏览器里登录，后台经 CDP 自动捕获 Cookie。
//
// 返回后立即进入 pending；前端轮询 GetGLMAutoLoginStatus 获知结果。
func (a *App) StartGLMAutoLogin() error {
	a.muGLMLogin.Lock()
	defer a.muGLMLogin.Unlock()
	if a.glmLogin != nil {
		if st, _ := a.glmLogin.Status(); st == "pending" {
			return errors.New("已有智谱清言登录流程进行中，请先在浏览器完成登录或取消")
		}
	}
	sess, err := loginglm.AutoLogin(a.cfg.AuthDir, func(r loginglm.Result) {
		// 落盘成功后重载账号池（在后台 goroutine 里执行）
		a.reloadAccounts()
		a.afterAccountAdded(provider.GLM)
		log.Printf("glm 自动登录完成，账号池已重载 uid=%s", r.UID)
	})
	if err != nil {
		return err
	}
	a.glmLogin = sess
	return nil
}

// GetGLMAutoLoginStatus 查询自动登录状态。
// 返回 status（idle/pending/success/failed/cancelled）、错误信息与成功时的 uid。
func (a *App) GetGLMAutoLoginStatus() map[string]any {
	a.muGLMLogin.Lock()
	sess := a.glmLogin
	a.muGLMLogin.Unlock()
	if sess == nil {
		return map[string]any{"status": "idle"}
	}
	status, err := sess.Status()
	out := map[string]any{"status": status}
	if err != nil {
		out["error"] = err.Error()
	}
	if r, ok := sess.Result(); ok {
		out["uid"] = r.UID
		out["nickname"] = r.Nickname
	}
	return out
}

// CancelGLMAutoLogin 取消自动登录并关闭浏览器。
func (a *App) CancelGLMAutoLogin() error {
	a.muGLMLogin.Lock()
	sess := a.glmLogin
	a.muGLMLogin.Unlock()
	if sess == nil {
		return errors.New("没有进行中的智谱清言登录")
	}
	sess.Cancel()
	return nil
}

// completeQwenWorkLogin 登录成功：写 auth 文件、重载账号池。
// 千问办公无签到活动（每日积分服务端被动发放），不做首次签到。
func (a *App) completeQwenWorkLogin(r loginqwenwork.Result) {
	log.Printf("qwenwork 登录成功 uid=%s nickname=%s expires_in=%d refresh_token=%t",
		r.UID, r.Nickname, r.ExpiresIn, r.RefreshToken != "")
	fp, err := loginqwenwork.SaveAuth(a.cfg.AuthDir, r)
	if err != nil {
		log.Printf("qwenwork 登录保存凭证失败 uid=%s err=%v", r.UID, err)
		return
	}
	log.Printf("qwenwork 登录凭证已保存 uid=%s file=%s", r.UID, filepath.Base(fp))
	a.reloadAccounts()
	a.finishLogin()
	a.afterAccountAdded(provider.QwenWork)
	// 首屏初始化（顺序敏感，串行执行）：
	// 1) 刷新余额 —— 若 Poll 兑换的首个 token 无效（实测 OAuth 兑换 token 调 /user/info
	//    会 401 invalid-credential），refreshIfSessionDead 会自动换新 token；
	// 2) 之后再用有效 token 拉昵称兑底（Poll 兑换的 JWT 实测无 username 字段，
	//    refresh 后的 device_token 才有），写回 auth 文件，否则面板显示 hex uid。
	a.safeGo(func() {
		var nickname = r.Nickname
		if remain, err := a.RefreshCredits(r.UID); err != nil {
			log.Printf("qwenwork 新账号积分获取失败 %s: %v", r.Nickname, err)
		} else {
			log.Printf("qwenwork 新账号积分获取完成 %s: %d", r.Nickname, remain)
		}
		if nickname == "" {
			rt := a.runtime(provider.QwenWork)
			if rt == nil || rt.Upstream == nil {
				return
			}
			au := rt.Pool.AuthByUID(r.UID)
			if au == nil {
				return
			}
			qw, ok := rt.Upstream.(*qwenwork.Client)
			if !ok {
				return
			}
			if nick, nerr := qw.FetchNickname(au); nerr == nil && nick != "" {
				nickname = nick
				au.Nickname = nick // AuthByUID 返回池内指针，改字段即生效；SaveAtomic 自带锁
				_ = au.SaveAtomic()
				log.Printf("qwenwork 昵称兑底成功 uid=%s nickname=%s", r.UID, nick)
			} else if nerr != nil {
				log.Printf("qwenwork 昵称兑底失败 uid=%s err=%v", r.UID, nerr)
			}
		}
	})
}

// mustLoadQwenWork 重新扫描千问办公凭证目录（错误仅记日志）。
func mustLoadQwenWork(dir string) []*auth.Auth {
	auths, err := auth.LoadQwenWorkDir(dir)
	if err != nil {
		log.Printf("reload qwenwork accounts: %v", err)
		return nil
	}
	return auths
}

func (a *App) finishLogin() {
	a.muLogin.Lock()
	a.loginBusy = false
	a.loginCtx, a.loginCancel, a.loginClient = nil, nil, nil
	a.loginKind = ""
	a.muLogin.Unlock()
}

// setLoginError 记录本次登录的终态错误（供面板展示）。调用方需持有 a.muLogin 或在其外调用。
func (a *App) setLoginError(msg string) {
	a.muLogin.Lock()
	a.loginErr = msg
	a.muLogin.Unlock()
}

// peekLoginError 读取本次登录的终态错误（不清空）。
//
// 故意**非破坏式**：`/api/state` 有多个调用方（页面加载、其他轮询），
// 若读取即清空，面板的登录轮询可能拿不到而被别的调用偷走，toast 就永远不显示了。
// 由下一次 startLogin 置空。
func (a *App) peekLoginError() string {
	a.muLogin.Lock()
	defer a.muLogin.Unlock()
	return a.loginErr
}

// reloadAccounts 用 auths 目录最新文件对齐账号池。
// 注意：oczen 不在此列——匿名虚拟账号没有凭证文件，
// SyncToDir 会因「目录扫描不到」而把它从池里剔除，故只能由 main 装配时注入一次。
func (a *App) reloadAccounts() {
	if rt := a.runtime(provider.WorkBuddy); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadWorkBuddyDir(a.cfg.AuthDir, a.cfg.Region)
		if err != nil {
			log.Printf("reload workbuddy accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.TraeWork); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadTraeDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload traework accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.Qoder); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadQoderDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload qoder accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.QoderCN); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadQoderCNDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload qodercn accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.QoderCOM); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadQoderCOMDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload qodercom accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.WorkBuddyAI); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadWorkBuddyAiDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload workbuddyai accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.GLM); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadGLMDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload glm accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.QwenWork); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadQwenWorkDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload qwenwork accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.MonkeyCode); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadMonkeyCodeDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload monkeycode accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.Raccoon); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadRaccoonDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload raccoon accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.Loomy); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadLoomyDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload loomy accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	// 豆包：扫码/粘贴落盘后必须在这里重新入池，否则账号在面板上不出现
	// （2026-11-15 上游漏过：只在 main.go 启动路径加了加载，reloadAccounts 漏掉，
	// 表现为「日志说账号已添加，面板就是没有」）。
	if rt := a.runtime(provider.Doubao); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadDoubaoDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload doubao accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	// Cline：一把官方 API Key = 一个账号，凭据由面板「粘贴 API Key」写入。
	if rt := a.runtime(provider.Cline); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadClineDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload cline accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	// Lingxi：一个 WPS 账号一份 wps_sid（灵犀侧开通），凭据由面板「粘贴 wps_sid」写入。
	if rt := a.runtime(provider.Lingxi); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadLingxiDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload lingxi accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
}

// CheckinAccount 单个账号立即签到。
func (a *App) CheckinAccount(uid string) (scheduler.CheckinResult, error) {
	rt, _ := a.findRuntimeAuth(uid)
	if rt == nil || rt.Scheduler == nil {
		return scheduler.CheckinResult{}, fmt.Errorf("unknown account %s", uid)
	}
	if a.noExplicitCheckinKind(rt.Kind) {
		if rt.Kind == provider.WorkBuddyAI {
			return scheduler.CheckinResult{}, fmt.Errorf("workbuddyai 渠道无需手动签到，已定时自动领取日活奖励")
		}
		return scheduler.CheckinResult{}, fmt.Errorf("%s 渠道不支持手动签到", rt.Kind)
	}
	res, err := rt.Scheduler.CheckinAccount(uid)
	if err != nil {
		log.Printf("checkin failed uid=%s err=%v", uid, err)
		return res, err
	}
	log.Printf("checkin uid=%s ok=%t retryable=%t msg=%s remain=%d has_remain=%t", uid, res.OK, res.Retryable, res.Msg, res.Remain, res.HasRemain)
	return res, nil
}

// CheckinAll 全部账号立即签到。
func (a *App) CheckinAll() []scheduler.CheckinResult {
	results := make([]scheduler.CheckinResult, 0)
	for _, rt := range a.runtimesSnapshot() {
		if !ownAccounts(rt) || rt.Scheduler == nil {
			continue
		}
		if a.noExplicitCheckinKind(rt.Kind) { // 无签到活动渠道，跳过
			continue
		}
		for _, st := range rt.Pool.List() {
			if st.Disabled {
				results = append(results, scheduler.CheckinResult{UID: st.UID, Msg: "账号已禁用"})
				continue
			}
			res, err := rt.Scheduler.CheckinAccount(st.UID)
			if err != nil {
				res = scheduler.CheckinResult{UID: st.UID, Msg: err.Error()}
			}
			results = append(results, res)
		}
	}
	ok := 0
	for _, r := range results {
		if r.OK {
			ok++
		}
	}
	log.Printf("批量签到完成：total=%d ok=%d failed=%d", len(results), ok, len(results)-ok)
	return results
}

// CreditRefreshInterval 积分自动刷新间隔。
// 无签到活动的渠道（如 WorkBuddy 国际版）积分不随签到更新，
// 若不定期刷新：面板长期显示旧值（新账号则一直为 0），
// 且 Pool.Pick() 按积分排序会因此长期选错账号。
const CreditRefreshInterval = 10 * time.Minute

// refreshIfSessionDead 上游报「登录态失效」时刷新一次 token 并写回，返回是否已刷新。
//
// 为何不能只依赖 NeedsRefresh：它比的是本地 expiresAt，而本地时钟可能是错的——
// 例如 token 已在别处（另一实例/客户端）被轮换、或上次刷新后未落盘，
// 此时本地仍显示「有效」而上游已拒绝 → 不刷新就永久卡在 401（积分恒为 0、明细恒为空）。
// 故必须对 401 本身做一次「刷新 + 重试」。
func (a *App) refreshIfSessionDead(rt *Runtime, au *auth.Auth, err error) bool {
	var ue *provider.Error
	if !errors.As(err, &ue) || ue.Kind != provider.ErrSessionDead {
		return false
	}
	if au.RefreshToken == "" {
		return false
	}
	log.Printf("session dead, refreshing platform=%s uid=%s", rt.Kind, au.UID)
	// 单飞：同一账号的并发 401 只放一次刷新出去（refresh_token 单会话，并发刷新必然一方冲突）。
	// 此处刻意不做 NeedsRefresh 重检 —— session 已被上游作废，而本地 expiresAt 可能还没到期。
	rerr := provider.RefreshOnce(au, func() error {
		if err := rt.Upstream.RefreshToken(au); err != nil {
			return err
		}
		// 刷新成功必须落盘：否则下次启动又拿旧 token，重回 401。
		if serr := au.SaveAtomic(); serr != nil {
			log.Printf("session dead refresh save failed platform=%s uid=%s err=%v", rt.Kind, au.UID, serr)
		}
		return nil
	})
	if rerr != nil {
		log.Printf("session dead refresh failed platform=%s uid=%s err=%v", rt.Kind, au.UID, rerr)
		return false
	}
	return true
}

// creditSnapshot 实时拉取明细并算出「可消耗余额」「临期额度」「不可消耗余额」三口径，
// 成功即回写 pool 快照 + ledger 差分。三者同源于 UserResourceDetail 的单次响应：remain 即
// pool 路由口径的可消耗余额，临期额度为其中 provider.ExpiringDays 个自然日内到期的部分
// （**仅展示**，R112 起不参与选号），
// 不可消耗部分由条目的 Usable 标记汇总得到（渠道不区分专用池时为 0；渠道不下发到期时间时
// 临期为 0，如 Qoder）。遇 401 自动刷新 token 并重试一次（见 refreshIfSessionDead）。
//
// 顶层（卡片/汇总条/Pick 选号）与明细弹层从此同源：旧实现里 pool 快照只被「刷新事件」
// （手动刷新/全部刷新/自动循环）更新，而明细是 hover 时的实时值，两者必然相差区间内消耗量
// ——面板「同屏两个数字对不上」实为时差而非上游口径问题（已实测同响应内上游汇总字段==明细池
// 相加）。hover 明细也回写后，弹层展开那一刻全屏数字同源于同一响应。
func (a *App) creditSnapshot(rt *Runtime, au *auth.Auth) (remain int64, items []provider.ResourceItem, expiring, unusable int64, err error) {
	remain, items, err = rt.Upstream.UserResourceDetail(au)
	if err != nil && a.refreshIfSessionDead(rt, au, err) {
		remain, items, err = rt.Upstream.UserResourceDetail(au)
	}
	if err != nil {
		// 保留上次快照的旧值，但标记为「待刷新」（D5）：只留旧数字会让用户把它当实时余额，
		// 而「刷新积分」失败只有一条瞬时的 toast。**不得**写 0（会被读成「额度用光」）。
		rt.Pool.MarkCreditStale(au.UID)
		return 0, nil, 0, 0, err
	}
	_, unusable = provider.Summarize(items)
	// 临期额度：自然日口径（config.schedule.expiring_days 个自然日内到期，次日 00:00 失效算今日）。
	// R112 起**仅展示**（面板三口径/汇总条），不参与选号——选号用下面的 earliest。
	// 窗口可配 1/2/7（R112b），与运行统计三桶同源。
	now := time.Now()
	expiring = provider.ExpiringWithinDays(items, a.expiringDays(), now)
	// 最早到期时刻：Pick() 的第一排序键（R112）。ok=false（如 Qoder 不下发到期时间）
	// 时返回零值，pool 会把它排到「有到期信息」的账号之后按余额兜底。
	earliest, _ := provider.EarliestExpire(items, now)
	// 差分记账：与上次快照对比产出 earn/spend/expire 流水（锦上添花，失败不干扰）
	if a.ledger != nil {
		a.ledger.DiffCredits(rt.Kind.String(), au.UID, remain, items)
	}
	rt.Pool.SetCreditDetail(au.UID, remain, expiring, unusable, earliest)
	return remain, items, expiring, unusable, nil
}

// creditTotals 取三口径小计（不含 items），并在同一响应上喂入运行统计的最近临期。
func (a *App) creditTotals(rt *Runtime, au *auth.Auth) (usable, expiring, unusable int64, err error) {
	remain, items, expiring, unusable, err := a.creditSnapshot(rt, au)
	if err != nil {
		return 0, 0, 0, err
	}
	// 运行统计：账号最近临期喂入（复用同一响应的 items，免二次上游调用）
	a.applyExpiryFromItems(au.UID, items)
	return remain, expiring, unusable, nil
}

// StartCreditAutoRefresh 后台定期刷新指定渠道的账号积分。
// 启动立即刷一次，之后每隔 interval 一次；单账号失败不影响其他账号。
//
// 范围限制在传入的 kinds：国内版 workbuddy 有自己的签到刷新途径，
// 不纳入此循环，以免改变其行为。
func (a *App) StartCreditAutoRefresh(ctx context.Context, kinds []provider.Kind, interval time.Duration) {
	if interval <= 0 {
		interval = CreditRefreshInterval
	}
	go func() {
		refresh := func() {
			for _, k := range kinds {
				rt := a.runtime(k)
				if rt == nil || rt.Pool == nil || rt.Upstream == nil || rt.Alias {
					continue
				}
				for _, st := range rt.Pool.List() {
					if st.Disabled {
						// 停用账号不再刷资源：清掉引擎里的临期残留（sidecar 对 disabled 账号
						// 仍轮询 resource；此处写空值达到同等效果，防「最近临期」行冻结旧值）
						a.applyExpiryFromItems(st.UID, nil)
						continue
					}
					au := rt.Pool.AuthByUID(st.UID)
					if au == nil {
						continue
					}
					// token 临近过期时先刷新（国际版 token 有效期长，通常不触发）。
					// 走单飞：本循环与请求路径/保活/费率是并发的，同账号并发刷新会互相作废 refresh_token。
					if au.NeedsRefresh(10 * time.Minute) {
						if err := provider.RefreshOnce(au, func() error {
							if !au.NeedsRefresh(10 * time.Minute) {
								return nil // 已被并发的另一次刷新刷过
							}
							if rerr := rt.Upstream.RefreshToken(au); rerr != nil {
								return rerr
							}
							if serr := au.SaveAtomic(); serr != nil {
								log.Printf("credit auto-refresh token save failed platform=%s uid=%s err=%v", k, st.UID, serr)
							}
							return nil
						}); err != nil {
							log.Printf("credit auto-refresh token refresh failed platform=%s uid=%s err=%v", k, st.UID, err)
							continue
						}
					}
					usable, expiring, unusable, err := a.creditTotals(rt, au)
					if err != nil {
						log.Printf("credit auto-refresh failed platform=%s uid=%s err=%v", k, st.UID, err)
						continue
					}
					log.Printf("credit auto-refresh platform=%s uid=%s remain=%d expiring=%d unusable=%d", k, st.UID, usable, expiring, unusable)
				}
			}
		}
		refresh() // 启动即刷：新账号不必等下一个周期
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				refresh()
			}
		}
	}()
}

// PricingRefreshInterval 模型列表与费率的后台自动刷新间隔。
// 两者都随上游变动，且面板依赖它们展示，故定期刷新保持新鲜。
const PricingRefreshInterval = 30 * time.Minute

// StartPricingAutoRefresh 后台定期刷新「模型列表 + 费率」。
// 启动立即刷一次：否则刚启动时费率缓存为空，面板下方全是 unknown，观感不佳。
// 之后每隔 interval 一次；取消 ctx 即停止。
func (a *App) StartPricingAutoRefresh(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = PricingRefreshInterval
	}
	go func() {
		// 启动刷新：同时失效动态模型缓存，保证模型列表也是新的
		if a.handler != nil {
			a.handler.InvalidateModels()
		}
		a.refreshChannelModels() // 填充模型缓存（issue #40：面板只读缓存，必须有填充源）
		a.RefreshPricing()
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				a.refreshChannelModels() // 同上：随费率一起周期性拉新
				a.RefreshPricing()
			}
		}
	}()
}

// refreshChannelModels 拉取各渠道模型列表并填充 handler 的模型缓存。
//
// 为什么必须有这一步（issue #40）：费率面板读 CachedChannelModels（只读缓存、
// 不发网络请求），而缓存 rt.models 此前**只有 /v1/models 请求会填充**——
// RefreshPricing 只拉费率不拉模型。于是冷启动后，凡无静态兑底表的渠道
// （qodercn/qodercom）在面板上整组消失，直到某个客户端碰巧请求了 /v1/models。
// 故模型列表的填充必须与费率刷新同样走后台定时路径。
//
// 网络开销可控：ChannelModels 内部 fetchRuntimeModels 自带 1h TTL 与
// 5min 失败负缓存，与本函数的 30min 调度配合，不会打爆上游。
func (a *App) refreshChannelModels() {
	if a.handler == nil {
		return
	}
	a.handler.ChannelModels()
}

// RefreshCredits 刷新单个账号积分（返回可消耗余额）。
func (a *App) RefreshCredits(uid string) (int64, error) {
	rt, au := a.findRuntimeAuth(uid)
	if rt == nil || au == nil {
		return 0, fmt.Errorf("unknown account %s", uid)
	}
	if rt.Kind == provider.Oczen {
		// 匿名通道无积分概念，面板显示「不适用」，无刷新语义。
		return 0, fmt.Errorf("OpenCodeZen 匿名通道无积分，不适用")
	}
	if rt.Custom {
		// 自定义渠道（R66）无积分接口：凭据本体是渠道级 api_key（对话转发用），
		// 不拒绝会落入 creditSnapshot 把 pool 快照写成 0（UserResourceDetail 恒返回空），
		// 让人误读成「额度已用光」。
		return 0, fmt.Errorf("%s 为自定义渠道，无积分概念，不适用", rt.Kind)
	}
	log.Printf("credits refresh start platform=%s uid=%s", rt.Kind, uid)
	usable, expiring, unusable, err := a.creditTotals(rt, au)
	if err != nil {
		log.Printf("credits refresh failed platform=%s uid=%s err=%v", rt.Kind, uid, err)
		return 0, err
	}
	log.Printf("credits refresh success platform=%s uid=%s remain=%d expiring=%d unusable=%d", rt.Kind, uid, usable, expiring, unusable)
	return usable, nil
}

// RefreshAll 刷新全部账号积分，返回汇总（供托盘消息框 / Web UI）。
func (a *App) RefreshAll() RefreshSummary {
	a.refreshMu.Lock()
	if a.refreshing || a.closed.Load() {
		a.refreshMu.Unlock()
		return RefreshSummary{Busy: true}
	}
	a.refreshing = true
	done := make(chan struct{})
	a.refreshDone = done
	a.refreshMu.Unlock()
	defer func() {
		a.refreshMu.Lock()
		a.refreshing = false
		a.refreshDone = nil
		a.refreshMu.Unlock()
		close(done) // 先解除记录再广播：等的人醒来时状态已是「空闲」
	}()
	sum := RefreshSummary{Platforms: map[string]PlatformSummary{}}
	for _, rt := range a.runtimesSnapshot() {
		if !ownAccounts(rt) || rt.Upstream == nil {
			continue
		}
		// oczen 无积分可刷：纳入只会产生一条无意义的「无积分」失败记录。
		if rt.Kind == provider.Oczen {
			continue
		}
		// 自定义渠道（R66）同样无积分概念：占位账号无 access/refresh token，
		// UserResourceDetail 恒返回空。纳入只会把每个自定义渠道都记成一条
		// 「no token」假失败（面板报「失败 N」噪音）。
		if rt.Custom {
			continue
		}
		ps := PlatformSummary{Accounts: []AccountRefresh{}}
		for _, st := range rt.Pool.List() {
			au := rt.Pool.AuthByUID(st.UID)
			// 凭据可用性判据：accessToken 或 refreshToken 任一非空即可。
			// glm 的 accessToken 允许为空（凭据本体是 refresh_token，见 LoadGLMDir），
			// 只查 accessToken 会把它误判成「no token」而永不刷新。
			if au == nil || (au.AccessTokenValue() == "" && au.RefreshTokenValue() == "") {
				ps.Failed++
				ps.Accounts = append(ps.Accounts, AccountRefresh{UID: st.UID, OK: false, Msg: "no token"})
				continue
			}
			if usable, _, _, err := a.creditTotals(rt, au); err == nil {
				ps.OK++
				ps.Accounts = append(ps.Accounts, AccountRefresh{UID: st.UID, OK: true, Remain: usable})
			} else {
				ps.Failed++
				ps.Accounts = append(ps.Accounts, AccountRefresh{UID: st.UID, OK: false, Msg: shortErr(err)})
				log.Printf("credits refresh failed platform=%s uid=%s err=%v", rt.Kind, st.UID, err)
			}
		}
		sum.Total += ps.OK + ps.Failed
		sum.OK += ps.OK
		sum.Failed += ps.Failed
		sum.Platforms[rt.Kind.String()] = ps
	}
	return sum
}

// RefreshSummary 积分刷新汇总（托盘消息框内容）。
type RefreshSummary struct {
	Busy      bool                       `json:"busy"`
	Total     int                        `json:"total"`
	OK        int                        `json:"ok"`
	Failed    int                        `json:"failed"`
	Platforms map[string]PlatformSummary `json:"platforms"`
}

// PlatformSummary 单个渠道汇总。
type PlatformSummary struct {
	OK       int              `json:"ok"`
	Failed   int              `json:"failed"`
	Accounts []AccountRefresh `json:"accounts"`
}

// AccountRefresh 单账号刷新结果。
type AccountRefresh struct {
	UID    string `json:"uid"`
	OK     bool   `json:"ok"`
	Remain int64  `json:"remain"`
	Msg    string `json:"msg,omitempty"`
}

// RemoveAccount 删除账号（auth 文件 + 内存池）。
// oczen 是唯一例外：匿名虚拟账号不可删除（需求约束），返回明确错误而非默默失败。
func (a *App) RemoveAccount(uid string) error {
	rt, au := a.findRuntimeAuth(uid)
	if rt == nil || au == nil {
		return fmt.Errorf("unknown account %s", uid)
	}
	if rt.Kind == provider.Oczen {
		return fmt.Errorf("OpenCodeZen 匿名通道账号不可删除")
	}
	if rt.Custom {
		var next []custom.ChannelConfig
		for _, cc := range a.cfg.CustomChannels {
			if !strings.EqualFold(cc.Name, rt.Kind.String()) {
				next = append(next, cc)
			}
		}
		return a.SetCustomChannels(next)
	}
	if au.FilePath != "" {
		_ = os.Remove(au.FilePath)
	}
	rt.Pool.Remove(uid)
	log.Printf("已删除账号 %s", shortUID(uid))
	return nil
}

// DisableAccount 停用/启用账号。
// oczen 匿名账号不可停用：停用后无法从面板恢复，而该渠道只有一个虚拟账号，
// 停用等于禁用整个渠道。
func (a *App) DisableAccount(uid string, disabled bool) error {
	rt, _ := a.findRuntimeAuth(uid)
	if rt == nil || rt.Pool == nil {
		return fmt.Errorf("unknown account %s", uid)
	}
	if rt.Kind == provider.Oczen {
		return fmt.Errorf("OpenCodeZen 匿名通道账号不可停用/启用")
	}
	if rt.Custom {
		var next []custom.ChannelConfig
		for _, cc := range a.cfg.CustomChannels {
			if strings.EqualFold(cc.Name, rt.Kind.String()) {
				en := !disabled
				cc.Enabled = &en
			}
			next = append(next, cc)
		}
		return a.SetCustomChannels(next)
	}
	rt.Pool.SetDisabled(uid, disabled)
	if disabled {
		log.Printf("已停用账号 %s", shortUID(uid))
	} else {
		log.Printf("已启用账号 %s", shortUID(uid))
	}
	return nil
}

// ResourceDetail 查询单个账号积分明细（含可用/不可用/临期小计）。
// 返回的 remain 与 items 同时给出：remain 供 pool 口径对账，items 供 UI 明细展示。
// 取数经 creditSnapshot：实时拉取的同时把同一响应回写 pool 快照，故面板展开明细后
// 卡片顶层与弹层同源一致，不再依赖刷新按钮弥合时差；401 自愈亦在 creditSnapshot 内。
func (a *App) ResourceDetail(uid string) (remain int64, items []provider.ResourceItem, expiring, unusable int64, err error) {
	rt, au := a.findRuntimeAuth(uid)
	if rt == nil || au == nil || rt.Upstream == nil {
		return 0, nil, 0, 0, fmt.Errorf("unknown account %s", uid)
	}
	if rt.Kind == provider.Oczen {
		return 0, nil, 0, 0, fmt.Errorf("OpenCodeZen 匿名通道无积分，不适用")
	}
	if rt.Custom {
		// 自定义渠道（R66）无明细接口：UserResourceDetail 恒返回空 items，
		// 不拒绝会让前端弹出一张空白明细层。
		return 0, nil, 0, 0, fmt.Errorf("%s 为自定义渠道，无积分明细，不适用", rt.Kind)
	}
	return a.creditSnapshot(rt, au)
}

// ---------------------------------------------------------------------------
// 配置操作
// ---------------------------------------------------------------------------

// SetCheckinTimes 更新自动签到时间（HH:MM）并推送给跟随全局配置的调度器。
// SetExpiringDays 更新「积分汇总」临期口径（自然日，1/2/7）：保存配置 → 推给所有
// 调度器 → **立即刷一轮积分**让面板当场生效。
//
// 为什么必须立即刷：expiring 只在上游响应到达时计算并写进 pool 快照（见 creditSnapshot），
// 不主动刷的话用户把下拉框从 1 天改成 7 天后，界面要等到下一次 10 分钟的自动刷新
// 才有变化，看起来像没生效。刷新是**复用已有账号的余额端点**（每账号一次调用，与常规
// 10 分钟刷新同源、同量级），不是新增探测。
//
// 注意它**不参与选号**：选号判据只有 provider.EarliestExpire（R112），
// 这里是纯展示口径（R112b）。
func (a *App) SetExpiringDays(days int) error {
	if !config.IsExpiringDays(days) {
		return errors.New("临期口径仅支持 1/2/7 天")
	}
	a.mu.Lock()
	if a.cfg.Schedule.ExpiringDays == days {
		a.mu.Unlock()
		return nil // 值未变：不写盘、不刷积分（避免用户点两次就白打一轮上游）
	}
	a.cfg.Schedule.ExpiringDays = days
	err := config.Save(a.cfg, a.cfgPath)
	a.mu.Unlock()
	if err != nil {
		return err
	}
	// 推给所有调度器：签到路径也会写 expiring，不推的话它会继续用旧窗口算，
	// 并在下一次签到把 pool 里的值改回旧口径。
	for _, rt := range a.runtimesSnapshot() {
		if rt != nil && rt.Scheduler != nil {
			rt.Scheduler.SetExpiringDays(days)
		}
	}
	go a.RefreshAll() // 异步：接口立即返回，面板的旧数字在下一次 poll 时被新值替换
	log.Printf("临期口径已更新：%d 个自然日", days)
	return nil
}

func (a *App) SetCheckinTimes(times []string) error {
	minutes, err := config.ParseClockTimes(times)
	if err != nil {
		return err
	}
	clean := normalizeMinutes(minutes)
	if len(clean) == 0 {
		return errors.New("请至少保留一个签到时间")
	}
	formatted := make([]string, 0, len(clean))
	for _, m := range clean {
		formatted = append(formatted, fmt.Sprintf("%02d:%02d", m/60, m%60))
	}
	a.mu.Lock()
	a.cfg.Schedule.CheckinTimes = formatted
	a.cfg.Schedule.CheckinHours = nil
	err = config.Save(a.cfg, a.cfgPath)
	a.mu.Unlock()
	if err != nil {
		return err
	}
	// 只推给「签到时刻跟随全局配置」的调度器（issue #210）。
	//
	// 旧实现无条件广播给所有调度器，带来两个后果：
	//   - 显式配成 []int{} 的渠道（qwenwork/cline/oczen 等）只要用户改过一次
	//     签到时间，就会获得签到时刻，从此每天空跑必然失败的签到并把面板染红；
	//   - Qoder 双区的固定 10:00 窗口（上游活动开放时刻）会被全局时刻覆盖。
	// 故改成白名单式推送：声明了 FollowGlobalCheckin 的渠道才更新。
	for _, rt := range a.runtimesSnapshot() {
		if rt != nil && rt.Scheduler != nil && rt.Scheduler.FollowsGlobalCheckin() {
			rt.Scheduler.SetCheckinMinutes(clean)
		}
	}
	log.Printf("自动签到时间已更新：%s", strings.Join(formatted, "、"))
	return nil
}

// SetLoopGuard 更新思考链死循环检测（发癫拦截）开关：保存配置并即时生效。
// 生效机制：loopguard 的全局 atomic 开关，各渠道 Stream 在每次请求时读取，
// 热切换无需重启（下一个流式请求即按新值）。
func (a *App) SetLoopGuard(on bool) error {
	a.mu.Lock()
	a.cfg.Features.LoopGuard = on
	err := config.Save(a.cfg, a.cfgPath)
	a.mu.Unlock()
	if err != nil {
		return err
	}
	loopguard.SetEnabled(on)
	log.Printf("思考链死循环检测已%s", map[bool]string{true: "开启", false: "关闭"}[on])
	return nil
}

// SetBodyLog 开关请求体构成摘要记录（诊断用：定位上下文为何膨胀）。
func (a *App) SetBodyLog(on bool) error {
	a.mu.Lock()
	a.cfg.BodyLog = on
	err := config.Save(a.cfg, a.cfgPath)
	a.mu.Unlock()
	if err != nil {
		return err
	}
	ledger.SetBodyTrace(on)
	log.Printf("请求体摘要记录已%s", map[bool]string{true: "开启（写 data/ledger/body-trace-*.jsonl）", false: "关闭"}[on])
	return nil
}

// SetRepairToolPairing 开关「悬空 tool_call 自动修补」（R173/L27）：保存配置并热生效。
//
// 生效机制：开关值存在 server.Handler 的可热更新字段里（Handler.SetRepairToolPairing），
// 每个请求读一次，不需重启——与思考链防癫同款热切换口径。
func (a *App) SetRepairToolPairing(on bool) error {
	a.mu.Lock()
	a.cfg.RepairToolPairing = on
	err := config.Save(a.cfg, a.cfgPath)
	syncer := a.repairSyncer
	a.mu.Unlock()
	if err != nil {
		return err
	}
	if syncer != nil {
		syncer(on)
	}
	log.Printf("悬空 tool_call 修补已%s", map[bool]string{true: "开启", false: "关闭"}[on])
	return nil
}

// SetRepairToolPairingSyncer 注入修补开关的热更新回调（由 main.go 注入：推给 server.Handler）。
func (a *App) SetRepairToolPairingSyncer(fn func(on bool)) { a.repairSyncer = fn }

// SetListen 修改 API 监听主机 + 端口：保存配置并热切换监听。
func (a *App) SetListen(host string, port int) error {
	if port <= 0 || port > 65535 {
		return fmt.Errorf("端口无效：%d", port)
	}
	next := config.Listen{Host: host, Port: port}

	a.mu.Lock()
	defer a.mu.Unlock()
	// 对外暴露（非环回地址）必须同时设置管理密码：否则局域网任何设备
	// 都可无凭据访问面板（含登录入口、退出按钮）。与 SetAdminPassword 互成先决。
	if requireRemoteAuth(next) && strings.TrimSpace(a.cfg.AdminPass) == "" {
		return errors.New("监听非 127.0.0.1 时必须先设置「管理密码」（设置面板中一并保存）")
	}
	if err := a.serveLocked(next.Addr()); err != nil {
		return fmt.Errorf("监听 %s 失败（可能被占用）：%v", next.Addr(), err)
	}
	a.cfg.Listen = next
	if err := config.Save(a.cfg, a.cfgPath); err != nil {
		log.Printf("save config after listen change: %v", err)
	}
	log.Printf("API 监听已切换至 %s", next.Addr())
	return nil
}

// SetAdminPassword 修改管理面板密码（空串 = 关闭面板鉴权）。
// 当前监听为对外地址时不允许清空（见 SetListen）；改密码后所有旧会话立即失效。
func (a *App) SetAdminPassword(pass string) error {
	pass = strings.TrimSpace(pass)
	a.mu.Lock()
	if pass == "" && requireRemoteAuth(a.cfg.Listen) {
		a.mu.Unlock()
		return errors.New("监听非 127.0.0.1 时不允许清空管理密码")
	}
	a.cfg.AdminPass = pass
	err := config.Save(a.cfg, a.cfgPath)
	a.mu.Unlock()
	if err != nil {
		return err
	}
	a.auth.dropAll() // 密码变更：旧 cookie 的 label 失配，已自动失效，这里同步清内存
	log.Printf("管理密码已更新：%s", map[bool]string{true: "已启用", false: "已关闭"}[pass != ""])
	return nil
}

// SetAPIKey 修改 API 密钥。
func (a *App) SetAPIKey(key string) error {
	key = strings.TrimSpace(key)
	a.mu.Lock()
	a.cfg.APIKey = key
	err := config.Save(a.cfg, a.cfgPath)
	a.mu.Unlock()
	if err != nil {
		return err
	}
	a.handler.SetAPIKey(key)
	log.Printf("API-Key 已更新")
	return nil
}

// SetAutostart 设置/取消开机自启。
func (a *App) SetAutostart(on bool) error {
	if err := platform.SetAutostart(on); err != nil {
		return err
	}
	if on {
		log.Printf("已开启开机自启")
	} else {
		log.Printf("已关闭开机自启")
	}
	return nil
}

// AutostartEnabled 当前是否已开机自启。
func (a *App) AutostartEnabled() bool { return platform.AutostartEnabled() }

// ServerRunning 是否正在监听。
func (a *App) ServerRunning() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.httpSrv != nil
}

// SetCompat 保存模型名路由配置（compat 段）并写回 config.json。
func (a *App) SetCompat(defaultChannel string, maxTokensCap int, modelMap map[string]string) error {
	if modelMap == nil {
		modelMap = map[string]string{}
	}
	for _, v := range modelMap {
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("model_map 的值不能为空（应为 channel/model）")
		}
		if strings.Index(v, "/") <= 0 {
			return fmt.Errorf("model_map 值 %q 需为 channel/model 形式", v)
		}
	}
	a.mu.Lock()
	a.cfg.Compat.DefaultChannel = defaultChannel
	a.cfg.Compat.MaxTokensCap = maxTokensCap
	a.cfg.Compat.ModelMap = modelMap
	err := config.Save(a.cfg, a.cfgPath)
	a.mu.Unlock()
	if err != nil {
		return err
	}
	// 热更新外层兼容层的路由表：不同步的话新映射要重启才生效。
	if a.compatSyncer != nil {
		a.compatSyncer(defaultChannel, maxTokensCap, modelMap)
	}
	log.Printf("模型名路由配置已更新：default_channel=%q max_tokens_cap=%d model_map=%d 条",
		defaultChannel, maxTokensCap, len(modelMap))
	return nil
}

// SetCustomChannels 保存并热更新自定义渠道配置（R66）。
//
// api_key 脱敏回写处理（同 oczen key）：面板回显的是脱敏值（含 ****）。
// 用户没改动过某个渠道的 key 时，提交回来的仍是脱敏串——若原样落盘，
// 就会把真实密钥换成「sk-abc****wxyz」这种废值。故此处对每个渠道：
// 提交值是脱敏形态（isMaskedKey）则视为未修改，从现有配置按渠道名找回真实密钥。
// customRename 面板显式提交的「渠道标识改名」（R122）。
//
// 为什么必须显式提交：后端只比对新旧两张表，无法区分「改名」与「删掉一个 + 新增一个」——
// 前者要级联引用与密钥找回，后者不能。所以改名的意图只能由调用方说清楚。
type customRename struct {
	New string `json:"new"`
	Old string `json:"old"`
}

// SetCustomChannels 保存自定义渠道（向后兼容：不传 renames = 纯编辑，不涉及改名）。
// 改名请用 setCustomChannels（内部返回改名条数供面板如实告知）。
func (a *App) SetCustomChannels(channels []custom.ChannelConfig, renames ...customRename) error {
	_, err := a.setCustomChannels(channels, renames)
	return err
}

// setCustomChannels 保存自定义渠道并处理改名级联（R122）。
//
// 渠道标识**就是** provider.Kind：状态文件名、虚拟账号 UID、模型前缀、降级链与
// 思考强度映射全以它为键 ⇒ 改名不是改一个字段，而是一次级联：
//   - 面板提交的密钥是脱敏串时，按**新名**查不到必须回退查**旧名**找回真值
//     （否则真 key 会被空串覆盖并落盘，最致命的一条）；
//   - 联动改写 compat.model_map / compat.default_channel / model_fallback /
//     reasoning_efforts —— 这四类只校形状不校渠道存在性，不联动就是「配置还在、
//     永久静默失效」；
//   - 旧 state 文件改名留档为 .old（不搬到新名：里面的 UID 是 custom-<旧名>）；
//   - 降级链/思考强度在 Handler 里是另一份内存副本，必须重推 syncer。
func (a *App) setCustomChannels(channels []custom.ChannelConfig, renames []customRename) (int, error) {
	seen := map[string]bool{}
	for i := range channels {
		if isMaskedKey(channels[i].APIKey) { // 脱敏形态 = 未改动，保留现值
			channels[i].APIKey = ""
		}
		if err := channels[i].Validate(); err != nil {
			return 0, err
		}
		if seen[channels[i].Name] {
			return 0, fmt.Errorf("重复的渠道标识 %q", channels[i].Name)
		}
		seen[channels[i].Name] = true
	}
	a.mu.Lock()
	// 找回被提交为脱敏形态的密钥（按渠道名匹配现值；名字大小写不敏感，取值保留原文）
	prev := map[string]string{}
	prevNames := map[string]bool{}
	actualName := map[string]string{} // lower(name) → 配置里的原始写法
	for _, cc := range a.cfg.CustomChannels {
		key := strings.ToLower(cc.Name)
		prev[key] = cc.APIKey
		prevNames[key] = true
		actualName[key] = cc.Name
	}
	// 改名映射：lower(新名) → 旧名（lower），同时记下新名的原始大小写用于级联改写。
	ren := map[string]string{}
	renNew := map[string]string{}
	for _, r := range renames {
		// 渠道标识的唯一正规形态是小写（custom.ChannelConfig.Validate 会 ToLower）。
		// 故目标名先规范化，再比较：old → Old 等价于「没改名」⇒ 必须当 no-op 丢弃——
		// 否则 renNew 会写出 "Old/m1" 而落盘的 Kind 是 "old"，引用与路由大小写不一致。
		nw := strings.ToLower(strings.TrimSpace(r.New))
		od := strings.ToLower(strings.TrimSpace(r.Old))
		if nw == "" || od == "" || nw == od || !prevNames[od] {
			continue
		}
		if prevNames[nw] { // 目标名已被别的渠道占用 ⇒ 脏数据，丢弃
			continue
		}
		ren[nw] = od
		renNew[nw] = nw
	}
	for i := range channels {
		if channels[i].APIKey != "" {
			continue
		}
		key := strings.ToLower(channels[i].Name)
		k := prev[key]
		if k == "" { // 改名后按新名查不到 ⇒ 必须回退查旧名，否则真密钥被空串覆盖并落盘
			if od, ok := ren[key]; ok {
				k = prev[od]
			}
		}
		if k != "" {
			channels[i].APIKey = k
		}
	}
	compatTouched := 0
	if len(ren) > 0 {
		compatTouched = renameCustomRefs(a.cfg, ren, renNew)
	}
	a.cfg.CustomChannels = channels
	err := config.Save(a.cfg, a.cfgPath)
	syncer := a.customSyncer
	fbSyncer, efSyncer := a.fbSyncer, a.efSyncer
	fbRules, efforts := a.cfg.ModelFallback, a.cfg.ReasoningEfforts
	a.mu.Unlock()
	if err != nil {
		return 0, fmt.Errorf("保存配置失败：%w", err)
	}
	// 改名连带改写了降级链/思考强度映射，而这两张表在 server.Handler 里是**另一份内存副本**：
	// 只改 cfg 不推 syncer，热路径会继续拿旧 key 查（要到面板重存一次才能修好）。
	if len(ren) > 0 {
		if fbSyncer != nil {
			fbSyncer(fbRules)
		}
		if efSyncer != nil {
			efSyncer(efforts)
		}
	}
	for nwLower, od := range ren {
		renameCustomState(a.stateDir(), actualName[od]) // 旧 state 文件留 .old，不硬删
		log.Printf("自定义渠道标识已改名：%s → %s（引用配置联动 %d 处）",
			actualName[od], renNew[nwLower], compatTouched)
	}
	if syncer != nil {
		syncer(channels)
	}
	log.Printf("自定义渠道配置已更新：共 %d 个渠道", len(channels))
	return len(ren), nil
}

// renameCustomRefs 把以 `旧标识/` 为键或值前缀的引用配置改写成新标识（R122）：
// compat.model_map / compat.default_channel / model_fallback / reasoning_efforts。
// ren: lower(新名) → lower(旧名)；renNew: lower(新名) → 新名原始写法（保住大小写）。
// 返回改写条数，供面板如实告知。持 a.mu 调用。
func renameCustomRefs(cfg *config.Config, ren map[string]string, renNew map[string]string) int {
	// ren 的方向是「新→旧」（密钥找回靠它），而引用配置里出现的是**旧名** ⇒ 必须先倒转。
	// 同一个旧名被声明改成两个新名是脏数据（无法判断哪个是真），跳过它，不猜。
	cnt := map[string]int{}
	for _, od := range ren {
		cnt[od]++
	}
	to := make(map[string]string, len(ren))
	for nwLower, od := range ren {
		if cnt[od] == 1 {
			to[od] = renNew[nwLower]
		}
	}
	swap := func(s string) string {
		if i := strings.Index(s, "/"); i > 0 {
			if nw, ok := to[strings.ToLower(s[:i])]; ok {
				return nw + s[i:]
			}
		}
		return s
	}
	n := 0
	for k, v := range cfg.Compat.ModelMap {
		if nv := swap(v); nv != v {
			cfg.Compat.ModelMap[k] = nv
			n++
		}
	}
	if od := strings.ToLower(strings.TrimSpace(cfg.Compat.DefaultChannel)); od != "" {
		if nw, ok := to[od]; ok {
			cfg.Compat.DefaultChannel = nw
			n++
		}
	}
	for i := range cfg.ModelFallback {
		if v := swap(cfg.ModelFallback[i].From); v != cfg.ModelFallback[i].From {
			cfg.ModelFallback[i].From, n = v, n+1
		}
		for j := range cfg.ModelFallback[i].To {
			if v := swap(cfg.ModelFallback[i].To[j]); v != cfg.ModelFallback[i].To[j] {
				cfg.ModelFallback[i].To[j], n = v, n+1
			}
		}
	}
	for k, v := range cfg.ReasoningEfforts {
		if nk := swap(k); nk != k {
			delete(cfg.ReasoningEfforts, k)
			cfg.ReasoningEfforts[nk] = v
			n++
		}
	}
	return n
}

// renameCustomState 把旧渠道的状态文件留档为 .old（不搬到新名：旧文件里的 UID 是
// custom-<旧名>，搬过去等于塞进一堆对不上号的条目）。oldName 用配置里的原始写法
// （buildCustomRuntimes 就是按原始 Name 拼文件名）。
func renameCustomState(dir, oldName string) {
	// 旧名来自配置文件；渠道标识的合法字符集是 [A-Za-z0-9_-]，这里再挡一次路径分隔符，
	// 避免手改 config.json 造出的脏名字把 Rename 引到别的目录。
	if oldName == "" || oldName == "." || oldName == ".." || strings.ContainsAny(oldName, `/\`) {
		return
	}
	old := filepath.Join(dir, "state-custom-"+oldName+".json")
	if !fileExists(old) {
		return
	}
	if err := os.Rename(old, old+".old"); err != nil {
		log.Printf("迁移自定义渠道状态文件失败（%s）：%v", oldName, err)
	}
}

// resolveCustomKey 按渠道名取真实 api_key（供脱敏回显时的测试与保存路径使用）。
// 名称为空（面板新增渠道时只填了 URL/Key）则返回空串，交由调用方自行处理。
func (a *App) resolveCustomKey(name string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, cc := range a.cfg.CustomChannels {
		if strings.EqualFold(cc.Name, name) {
			return cc.APIKey
		}
	}
	return ""
}

// customChannelFeesMeta 返回渠道名 -> [接入点, 脱敏 key]，只给费率页用（R119）。
// 这里给的必须是 maskKey 后的脱敏串：费率页会被面板反复拉，批量发明文等于
// 把所有第三方 key 长期暴露在浏览器内存/抓包里。
func (a *App) customChannelFeesMeta() map[string][2]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make(map[string][2]string, len(a.cfg.CustomChannels))
	for _, cc := range a.cfg.CustomChannels {
		out[cc.Name] = [2]string{cc.BaseURL, maskKey(cc.APIKey)}
	}
	return out
}

// maskCustomChannels 返回配置的深拷贝，并将 api_key 脱敏（长头 + **** + 短尾，见 maskKey）。
// 脱敏串里的 **** 就是「未改动」标记，供 SetCustomChannels / 测试端点识别。
func maskCustomChannels(in []custom.ChannelConfig) []custom.ChannelConfig {
	out := make([]custom.ChannelConfig, 0, len(in))
	for _, cc := range in {
		if cc.APIKey != "" {
			cc.APIKey = maskKey(cc.APIKey)
		}
		if cc.Models != nil {
			cc.Models = append([]custom.ModelConfig(nil), cc.Models...)
		}
		out = append(out, cc)
	}
	return out
}

// SetCompatSyncer 注入 compat 热更新回调（由 main.go 注入，指向 gateway.SetCompat）。
func (a *App) SetCompatSyncer(fn func(defaultChannel string, maxTokensCap int, modelMap map[string]string)) {
	a.compatSyncer = fn
}

// SetModelFallbackSyncer 注入模型降级链热更新回调（由 main.go 注入：推给 server.Handler）。
func (a *App) SetModelFallbackSyncer(fn func(rules []config.ModelFallbackRule)) { a.fbSyncer = fn }

// SetModelFallback 保存模型降级链（设置面板可视化编辑）。
//
// 校验（后端是**唯一真相**，前端同一套校验只为即时反馈）：
//   - From/To 均须 "channel/model" 全路径；From 全局唯一；每链 To 至少一项、不含 From 自身
//   - Name（别名，R129）可选，空串 = 无别名；非空时按 validateAliases 的硬拒矩阵逐条拦下
//
// 返回的 warnings 是**软警告**（允许保存）：目前只有「别名与当前模型列表的某个裸名重合」。
// 空规则列表 = 清空禁用。保存即热生效（fbSyncer 推内层 handler 与兼容层，R129）。
func (a *App) SetModelFallback(rules []config.ModelFallbackRule) ([]string, error) {
	// 别名索引先建：下面校验 To 时要靠它识别「备胎里写了别名」。
	// 形态类硬拒（含 / 、空白/逗号/*、重名）仍由 validateAliases 统一点名，
	// 这里只取一份「合法别名 → 规则序号」用于 To 检查（脏名不进索引，与运行时同源）。
	aliasIdx := map[string]int{}
	for i, r := range rules {
		name := strings.TrimSpace(r.Name)
		if name == "" || strings.Contains(name, "/") || !config.ValidAliasName(name) {
			continue
		}
		if _, dup := aliasIdx[name]; !dup {
			aliasIdx[name] = i
		}
	}
	seen := map[string]bool{}
	for i := range rules {
		r := &rules[i]
		r.From = strings.TrimSpace(r.From)
		r.Name = strings.TrimSpace(r.Name)
		if strings.Index(r.From, "/") <= 0 {
			return nil, fmt.Errorf("规则 %d 的主模型 %q 需为 channel/model 形式", i+1, r.From)
		}
		if seen[r.From] {
			return nil, fmt.Errorf("主模型 %q 重复（每个主模型只允许一条规则）", r.From)
		}
		seen[r.From] = true
		tos := make([]string, 0, len(r.To))
		for _, to := range r.To {
			to = strings.TrimSpace(to)
			if to == "" {
				continue
			}
			// ⑥ 备胎链不得写别名（必须在「需为 channel/model 形式」之前判，
			// 否则用户只会看到一条不知道自己做错了什么的形态错误）。
			if j, isAlias := aliasIdx[to]; isAlias {
				return nil, fmt.Errorf("规则 %d 的备胎 %q 是规则 %d 的别名（备胎链只能写 channel/model 全路径，别名不参与备胎链）", i+1, to, j+1)
			}
			if strings.Index(to, "/") <= 0 {
				return nil, fmt.Errorf("主模型 %q 的备胎 %q 需为 channel/model 形式", r.From, to)
			}
			if to == r.From {
				return nil, fmt.Errorf("主模型 %q 的备胎不能是它自己", r.From)
			}
			tos = append(tos, to)
		}
		if len(tos) == 0 {
			return nil, fmt.Errorf("主模型 %q 的降级链为空（至少填一个备胎模型）", r.From)
		}
		r.To = tos
	}
	// ⑥ 的兜底（防御）：主模型也不得写别名——别名指向别名会让「一次请求最多
	// 降级一次 + 不自环」失去可静态证明性。
	for i, r := range rules {
		if _, isAlias := aliasIdx[r.From]; isAlias {
			return nil, fmt.Errorf("规则 %d 的主模型 %q 本身是别名（主力模型必须写 channel/model 全路径，别名指向别名不合法）", i+1, r.From)
		}
	}
	warns, err := a.validateAliases(rules)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.cfg.ModelFallback = rules
	err = config.Save(a.cfg, a.cfgPath)
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if a.fbSyncer != nil {
		a.fbSyncer(rules)
	}
	log.Printf("模型降级链已更新（%d 条规则，保存即热生效）", len(rules))
	return warns, nil
}

// validateAliases 校验别名矩阵（R129）。硬拒：含 `/`、含空白/逗号/`*`、与其他规则
// 的别名重名、与 compat.model_map 的键（含 `*` 通配键）重名、与任一渠道名重名。
// 返回的软警告：别名与当前模型列表里的某个裸名重合（运行时会按别名走，允许但提示）。
func (a *App) validateAliases(rules []config.ModelFallbackRule) ([]string, error) {
	idx := map[string]int{}
	for i, r := range rules {
		name := strings.TrimSpace(r.Name)
		if name == "" {
			continue
		}
		if strings.Contains(name, "/") {
			return nil, fmt.Errorf("规则 %d 的别名 %q 不能含 /（别名是裸名，不是 channel/model 形式）", i+1, name)
		}
		if !config.ValidAliasName(name) {
			return nil, fmt.Errorf("规则 %d 的别名 %q 不能含空白、逗号或 *", i+1, name)
		}
		if j, dup := idx[name]; dup {
			return nil, fmt.Errorf("规则 %d 的别名 %q 与规则 %d 重名（别名不可重复，且大小写敏感：Fast ≠ fast）", i+1, name, j+1)
		}
		idx[name] = i
	}
	if len(idx) == 0 {
		return nil, nil
	}

	a.mu.Lock()
	modelMap := map[string]string{}
	for k, v := range a.cfg.Compat.ModelMap {
		modelMap[k] = v
	}
	a.mu.Unlock()
	channels := map[string]bool{}
	for _, rt := range a.runtimesSnapshot() {
		if rt != nil {
			channels[rt.Kind.String()] = true
		}
	}
	// 保留名（含上游命名空间如 cline-free）也算渠道名：它们参与前缀解析
	for k := range provider.BuiltinKinds() {
		channels[k] = true
	}

	for name, i := range idx {
		if _, hit := modelMap[name]; hit {
			return nil, fmt.Errorf("规则 %d 的别名 %q 与 compat.model_map 的键重名（别名优先，同名会造出「有时走映射、有时走别名」的幽灵行为）", i+1, name)
		}
		if channels[name] {
			return nil, fmt.Errorf("规则 %d 的别名 %q 与渠道名重名（会搅乱 channel/model 前缀解析）", i+1, name)
		}
	}
	return a.aliasBareNameWarnings(idx), nil
}

// aliasBareNameWarnings 别名与真实模型的裸名重合时给出软警告（允许保存）。
// 运行时别名优先于 model_map / default_channel，用户需要知道这一点。
func (a *App) aliasBareNameWarnings(idx map[string]int) []string {
	if a.handler == nil {
		return nil
	}
	byKind := a.handler.CachedChannelModels()
	if len(byKind) == 0 {
		return nil
	}
	bare := map[string]bool{}
	for _, infos := range byKind {
		for _, mi := range infos {
			id := strings.TrimSpace(mi.ID)
			if id == "" {
				continue
			}
			bare[id] = true
			if i := strings.Index(id, "/"); i > 0 { // 命名空间形态（cline-free/x）也提供裸名视角
				bare[id[i+1:]] = true
			}
		}
	}
	var out []string
	for name := range idx {
		if bare[name] {
			out = append(out, fmt.Sprintf("别名 %q 与某个真实模型的裸名重合：运行时按别名走（别名优先于 model_map / default_channel）", name))
		}
	}
	sort.Strings(out) // 稳定输出（面板逐条提示，map 遍历序不确定）
	return out
}

// SetReasoningEffortsSyncer 注入思考强度映射热更新回调（由 main.go 注入：推给 server.Handler）。
func (a *App) SetReasoningEffortsSyncer(fn func(efforts map[string]string)) { a.efSyncer = fn }

// SetReasoningEfforts 保存思考强度注入映射（设置面板可视化编辑）。
// 校验：键（模型 ID，含 `*` 全局默认）与值（档位）trim 后均非空；删除 = 键缺席；
// 空 map = 清空禁用。哑管道：不校验档位取值合法性，上游吃什么档位由渠道模型自己说了算。
// 保存即热生效（efSyncer）。
func (a *App) SetReasoningEfforts(efforts map[string]string) error {
	clean := make(map[string]string, len(efforts))
	for k, v := range efforts {
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if k == "" {
			return fmt.Errorf("模型 ID 不能为空（`*` 为合法的全局默认键）")
		}
		if v == "" {
			return fmt.Errorf("模型 %q 的思考档位不能为空", k)
		}
		clean[k] = v
	}
	a.mu.Lock()
	a.cfg.ReasoningEfforts = clean
	err := config.Save(a.cfg, a.cfgPath)
	a.mu.Unlock()
	if err != nil {
		return err
	}
	if a.efSyncer != nil {
		a.efSyncer(clean)
	}
	log.Printf("思考强度映射已更新（%d 条，保存即热生效）", len(clean))
	return nil
}

// SetOczenSyncer 注入 oczen key 热更新回调（由 main.go 注入：写入渠道 client）。
func (a *App) SetOczenSyncer(fn func(key string)) { a.oczenSyncer = fn }

// TestOczenKey 验证 OpenCodeZen 凭证可用性（设置面板「测试」按钮）。
// apiKey 非空时先用该 key 临时写入渠道 client（测试后恢复原值），空则直接测当前生效凭证。
// 判定：200/429 均 return ok（200=配额正常，429=连通但限流，对匿名 key 属正常现象）。
//
// 测试后经同一个 backuplink.Replay 编排（与真实对话同源，见 issue #117）：直连被上游按地区
// 拒绝时机内自动改走备用通道；viaBackup 报告答复是否来自备用出口，面板据此如实展示——
// 原先只看 403 是看不出「代理到底有没有被用上」的。
func (a *App) TestOczenKey(apiKey string) (int, string, bool, error) {
	rt := a.runtime(provider.Oczen)
	if rt == nil {
		return 0, "", false, fmt.Errorf("oczen 渠道未启用")
	}
	c, ok := rt.Upstream.(*oczen.Client)
	if !ok {
		return 0, "", false, fmt.Errorf("oczen 渠道类型异常")
	}
	// 临时写入候选 key（含空串 = 测匿名）；结束后恢复配置值，保证面板「取消」不残留半生效状态
	orig := a.cfg.OczenAPIKey
	c.SetAPIKey(apiKey)
	defer c.SetAPIKey(orig)
	status, body, via, err := c.TestKey()
	if err != nil {
		return 0, body, via, fmt.Errorf("无法连接 OpenCodeZen（检查网络/代理）：%v", err)
	}
	return status, body, via, nil
}

// maskKey 脱敏形态：长头 + **** + 短尾（R121）。头取 12 个字符、尾取 4 个，但可见总量
// 不得超过原文一半（短 key 自动收缩头部，收到 4 字符以下就直接全遮）。
// 头部留长是硬需求：第三方 key 的**前缀**才是辨识度来源（百度千帆 bce-v3/ALTAK…、
// OpenAI sk-proj-…），只留 5 个字符根本看不出是哪家，不能假定密钥都形如 sk-…。
// 中间固定四个星（不泄漏长度），四星同时充当「面板未改动」标记（见 isMaskedKey）。
func maskKey(key string) string {
	r := []rune(strings.TrimSpace(key))
	if len(r) == 0 {
		return ""
	}
	if len(r) <= 12 {
		return maskedMark // 短到「露头 + 尾」就等于露大半原文，直接全遮
	}
	head, tail := 12, 4
	if head+tail > len(r)/2 {
		head = len(r)/2 - tail // 可见字符总量没有上限一半，短 key 自动收缩头部
	}
	if head < 4 {
		return maskedMark
	}
	return string(r[:head]) + maskedMark + string(r[len(r)-tail:])
}

// maskedMark 是脱敏串的中间标记，同时被当作「面板未改动过此字段」的记号（isMaskedKey）。
const maskedMark = "****"

// isMaskedKey 认一个字符串是不是脱敏形态（而不是用户真填的密钥）。
// 三种都认：新格式 ****、旧格式 …、更早的前端 … 占位——升级瞬间浏览器里可能还
// 渲染着旧脱敏串，当成真值落盘会把可用密钥洗成废值（这个判定同时活在 Go 与 JS 两侧）。
func isMaskedKey(s string) bool {
	return strings.Contains(s, maskedMark) || strings.Contains(s, "…") || strings.Contains(s, "••")
}

// SetBackupProxy 保存全局**备用上游通道**（单一代理地址，空串 = 关闭）并即时生效。
// 同时接收 oczenKey：设置 OpenCodeZen 自定义 API key（空 = 回匿名凭证）。
//
// 生效方式与旧的「每渠道代理」根本不同：此处**不重建任何渠道 Transport**，
// 只换 backuplink 内部的快照指针（决议 R57）——备用通道不参与常规请求，
// 渠道在命中地区拒绝时自己按需取用，因此没有「热更新接线表」可漏（旧实现
// 启动表 13 个渠道、热更新表只 10 个，traecode 两个表都没进）。
func (a *App) SetBackupProxy(raw, oczenKey string) error {
	raw = strings.TrimSpace(raw)
	if _, err := backuplink.Parse(raw); err != nil { // 空串合法（= 关闭）
		return err
	}
	a.mu.Lock()
	a.cfg.BackupProxy = raw
	if oczenKey != "\u0000unset\u0000" { // 哨兵：请求未携带该字段时不改动现有 key
		a.cfg.OczenAPIKey = strings.TrimSpace(oczenKey)
	}
	err := config.Save(a.cfg, a.cfgPath)
	a.mu.Unlock()
	if err != nil {
		return err
	}
	if err := backuplink.Set(raw); err != nil { // 已校验过，这里不应再失败
		return err
	}
	if a.oczenSyncer != nil {
		a.oczenSyncer(a.cfg.OczenAPIKey)
	}
	if raw == "" {
		log.Printf("备用上游通道已关闭（所有请求直连；上游回地区拒绝将原样透传）")
	} else {
		log.Printf("备用上游通道已配置：%s（仅渠道命中地区拒绝时自动取用，不影响常规请求）", raw)
	}
	return nil
}

// SetAccountNickname 修改账号显示名：写回 auth 文件 + 池内即时生效。
func (a *App) SetAccountNickname(uid, nickname string) error {
	nickname = strings.TrimSpace(nickname)
	if nickname == "" {
		return fmt.Errorf("显示名不能为空")
	}
	if len([]rune(nickname)) > 60 {
		return fmt.Errorf("显示名过长（最多 60 字符）")
	}
	rt, au := a.findRuntimeAuth(uid)
	if rt == nil || au == nil {
		return fmt.Errorf("unknown account %s", uid)
	}
	if rt.Kind == provider.Oczen {
		return fmt.Errorf("OpenCodeZen 匿名通道账号不可改名")
	}
	if au.FilePath == "" {
		return fmt.Errorf("账号 %s 无凭证文件，不可改名", uid)
	}
	a.mu.Lock()
	au.Nickname = nickname // 池内 AuthByUID 返回同一指针，改字段即生效
	err := au.SaveAtomic()
	a.mu.Unlock()
	if err != nil {
		return fmt.Errorf("保存显示名失败：%v", err)
	}
	log.Printf("账号显示名已更新 uid=%s nickname=%s", shortUID(uid), nickname)
	return nil
}

// LoginBusy 是否登录中。
func (a *App) LoginBusy() bool {
	a.muLogin.Lock()
	defer a.muLogin.Unlock()
	return a.loginBusy
}

// ---------------------------------------------------------------------------
// 面板数据（Web UI）
// ---------------------------------------------------------------------------

// AccountView 面板展示的账号（脱敏）。
type AccountView struct {
	UID      string `json:"uid"`
	Group    string `json:"group"` // workbuddy | workbuddyai | traework | qoder
	Nickname string `json:"nickname"`
	// Credits 本工具可消耗的积分余额（pool 路由依据）。
	Credits int64 `json:"credits"`
	// ExpiringCredits 可消耗余额中 24h 内（到期日≤明天）到期的部分，仅面板展示。
	ExpiringCredits int64 `json:"expiring_credits,omitempty"`
	// UnusableCredits 账号名下有、但本工具用不了的积分（如 TraeWork ep=1 专用池），
	// 仅面板展示；0 表示该渠道不区分或没有此类额度。
	UnusableCredits int64 `json:"unusable_credits"`
	// CreditsStale 余额口径不可信（旧版 state 或尚未完成首次成功刷新），UI 显示「待刷新」。
	CreditsStale bool `json:"credits_stale,omitempty"`
	// CreditsNA 积分概念不适用（如 OpenCodeZen 匿名通道），UI 显示「不适用」
	// 而非 0，并隐藏刷新积分与明细入口。
	CreditsNA bool `json:"credits_na,omitempty"`
	// CreditsUnit 计量单位：空 = 积分，"token" = Token 计数（不并入积分合计）。
	CreditsUnit string `json:"credits_unit,omitempty"`
	Cooling     bool   `json:"cooling"`
	Until       string `json:"until"`
	// UntilTS 解冻时刻的 unix 秒（0 = 无）。面板用它实时算「剩 X 时 X 分」，
	// 消除跨零点时 24h 文案被误读成 12h 的歧义。
	UntilTS  int64  `json:"until_ts,omitempty"`
	Reason   string `json:"reason"`
	Disabled bool   `json:"disabled"`
	// ModelCooling 模型级冷却（model → 解冻时刻）；仅该账号该模型限流，账号整体仍可用
	// （429/6004 上游按模型计）。面板据此区分「整号冷却」与「个别模型限流」。
	ModelCooling   map[string]string `json:"model_cooling,omitempty"`
	ErrCount       int               `json:"err_count"`
	LastCheckinOK  bool              `json:"last_checkin_ok"`
	LastCheckinAt  string            `json:"last_checkin_at"`
	LastCheckinMsg string            `json:"last_checkin_msg"`
	// SessionDead 登录态失效（401/登录已失效）：面板显示「需重新登录」+ 重登入口（#134）。
	SessionDead       bool   `json:"session_dead,omitempty"`
	SessionDeadReason string `json:"session_dead_reason,omitempty"`
}

// State Web UI 初始数据。
type State struct {
	Accounts       []AccountView `json:"accounts"`
	CheckinTimes   []string      `json:"checkin_times"`
	KeepaliveHours []int         `json:"keepalive_hours"`
	// ExpiringDays 面板「积分汇总·临期」的计算口径（自然日，1/2/7）。
	// 只影响展示，不参与选号（R112b）。老前端不读该字段也无害。
	ExpiringDays int    `json:"expiring_days"`
	ListenHost   string `json:"listen_host"`
	ListenPort   int    `json:"listen_port"`
	APIKey       string `json:"api_key"`

	// AdminPassSet 是否已配置管理密码（不回显密码本身）；
	// AuthEnabled = 面板鉴权已生效（密码非空）；
	// AuthSession = 当前浏览器 cookie 对应的口令指纹（已登录时非空且等于服务端口令指纹）。
	// 前端靠 AuthSession 判断登录态：HttpOnly cookie 不可读，但指纹可回显。
	AdminPassSet bool   `json:"admin_pass_set"`
	AuthEnabled  bool   `json:"auth_enabled"`
	AuthSession  string `json:"auth_session"`
	AuthRequired bool   `json:"auth_required"` // 当前监听地址是否必须配置密码（非环回）

	LoginBusy   bool   `json:"login_busy"`
	LoginError  string `json:"login_error"` // 上次登录终态错误（非空时面板提示失败而非「登录完成」）
	NextCheckin string `json:"next_checkin"`
	Version     string `json:"version"`
	Autostart   bool   `json:"autostart"`
	Running     bool   `json:"running"`

	// LanIP 非环回出口 IP（如 192.168.x.x），供面板在监听 0.0.0.0 时提示局域网可用的 API 地址。
	// 取不到（无网络/全部环回）时为空串。
	LanIP string `json:"lan_ip"`

	// Compat 模型名路由配置（只读，保存走 POST /api/config/compat）
	Compat struct {
		DefaultChannel string            `json:"default_channel"`
		MaxTokensCap   int               `json:"max_tokens_cap"`
		ModelMap       map[string]string `json:"model_map"`
		Channels       []string          `json:"channels"` // 可用渠道列表（供 UI 下拉）
	} `json:"compat"`

	// BackupProxy 全局备用上游通道（只读，保存走 POST /api/config/proxy）。
	// 注意：它**不参与常规请求**，仅当渠道自行判定上游按地区拒绝时在同请求内重放一次（R57）。
	BackupProxy string `json:"backup_proxy"`

	// BackupProxyActive 备用通道是否已生效（与 BackupProxy 非空等价，分开回显
	// 是为了让面板能区分「地址合法但进程内未生效」这种理论上不应存在的状态）。
	BackupProxyActive bool `json:"backup_proxy_active"`

	// OczenAPIKey OpenCodeZen 自定义 API key（只读脱敏回显：sk-xxx…尾4位；保存走同端点）。
	OczenAPIKey string `json:"oczen_api_key"`

	// LoopGuard 思考链死循环检测（发癫拦截）是否开启（只读，保存走 POST /api/config/loop_guard）。
	LoopGuard bool `json:"loop_guard"`

	// BodyLog 请求体摘要诊断是否开启（只读，保存走 POST /api/config/body_log）。
	BodyLog bool `json:"body_log"`

	// RepairToolPairing 悬空 tool_call 修补是否开启（只读，保存走 POST /api/config/repair_tool_pairing）。
	RepairToolPairing bool `json:"repair_tool_pairing"`

	// ModelFallback 模型降级链（保存走 POST /api/config/model_fallback）。
	ModelFallback []config.ModelFallbackRule `json:"model_fallback"`

	// ReasoningEfforts 思考强度注入映射（键=模型 ID 或 `*` 全局默认；保存走 POST /api/config/reasoning_efforts）。
	ReasoningEfforts map[string]string `json:"reasoning_efforts"`

	// CustomChannels 自定义第三方渠道列表（保存走 POST /api/config/custom_channels，R66）。
	CustomChannels []custom.ChannelConfig `json:"custom_channels"`
}

// GetState 返回面板初始数据。
func (a *App) GetState() State {
	a.mu.Lock()
	pass, listen := a.cfg.AdminPass, a.cfg.Listen
	a.mu.Unlock()
	authOn := strings.TrimSpace(pass) != ""
	brief := passBrief(pass)
	session := ""
	if authOn {
		session = brief // 仅当请求通过 authGuard 时才会走到这里（无有效 cookie 已被 401 拦截）
	}
	st := State{
		CheckinTimes:   a.checkinTimes(),
		KeepaliveHours: a.keepaliveHours(),
		ExpiringDays:   a.expiringDays(),
		ListenHost:     listen.Host,
		ListenPort:     listen.Port,
		APIKey:         a.cfg.APIKey,
		AdminPassSet:   authOn,
		AuthEnabled:    authOn,
		AuthSession:    session,
		AuthRequired:   requireRemoteAuth(listen),
		LoginBusy:      a.LoginBusy(),
		LoginError:     a.peekLoginError(),
		NextCheckin:    fmtTime(a.nextFire()),
		Version:        Version,
		Autostart:      a.AutostartEnabled(),
		Running:        a.ServerRunning(),
		LanIP:          lanIP(),
		LoopGuard:      a.cfg.Features.LoopGuard,
		BodyLog:        a.cfg.BodyLog,
	}
	// 悬空 tool_call 修补开关回显（L27/R173）：面板据此渲染开关，漏发会恒显示「开」。
	st.RepairToolPairing = a.cfg.RepairToolPairing
	st.ModelFallback = a.cfg.ModelFallback
	st.ReasoningEfforts = a.cfg.ReasoningEfforts
	if st.ReasoningEfforts == nil {
		st.ReasoningEfforts = map[string]string{}
	}
	st.Compat.DefaultChannel = a.cfg.Compat.DefaultChannel
	st.Compat.MaxTokensCap = a.cfg.Compat.MaxTokensCap
	st.Compat.ModelMap = a.cfg.Compat.ModelMap
	if st.Compat.ModelMap == nil {
		st.Compat.ModelMap = map[string]string{}
	}
	for _, rt := range a.runtimesSnapshot() {
		if rt != nil {
			st.Compat.Channels = append(st.Compat.Channels, rt.Kind.String())
		}
	}
	sort.Strings(st.Compat.Channels)
	st.BackupProxy = a.cfg.BackupProxy
	st.BackupProxyActive = backuplink.Enabled()
	// oczen key 脱敏回显（与自定义渠道同一套 maskKey，面板侧靠 **** 识别未改动）
	st.OczenAPIKey = maskKey(a.cfg.OczenAPIKey)
	// 自定义渠道路由的 api_key 同样脱敏回显（不把上游密钥明文送进面板载荷）。
	// 返回深拷贝而非配置引用，避免调用方意外改写配置。
	st.CustomChannels = maskCustomChannels(a.cfg.CustomChannels)
	st.Accounts = a.accountViews()
	return st
}

func (a *App) accountViews() []AccountView {
	statuses := a.allStatuses()
	out := make([]AccountView, 0, len(statuses))
	for _, s := range statuses {
		group := a.accountGroup(s.UID)
		out = append(out, AccountView{
			UID:             s.UID,
			Group:           group,
			Nickname:        s.Nickname,
			Credits:         s.Credits,
			ExpiringCredits: s.ExpiringCredits,
			UnusableCredits: s.UnusableCredits,
			CreditsStale:    s.CreditsStale,
			// 匿名与自定义渠道无积分：前端据此显示「不适用」
			CreditsNA:         a.creditsNAKind(group),
			Cooling:           s.Cooling,
			Until:             fmtTime(s.Until),
			Reason:            s.Reason,
			Disabled:          s.Disabled,
			ModelCooling:      fmtTimeMap(s.ModelCooling),
			ErrCount:          s.ErrCount,
			LastCheckinOK:     s.LastCheckinOK,
			LastCheckinAt:     fmtTime(s.LastCheckinAt),
			LastCheckinMsg:    s.LastCheckinMsg,
			SessionDead:       s.SessionDead,
			SessionDeadReason: s.SessionDeadReason,
		})
	}
	// 面板固定渠道序展示：OpenCodeZen → WorkBuddyCN → WorkBuddyAI → QoderCN → QoderCOM → TraeWork → 千问办公
	sortChannelsByOrder(out, func(v AccountView) provider.Kind { return provider.Kind(v.Group) })
	return out
}

// accountGroup 返回账号所属分组（workbuddy/traework）。
func (a *App) accountGroup(uid string) string {
	_, au := a.findRuntimeAuth(uid)
	if au != nil {
		if au.Kind != "" {
			return au.Kind
		}
		if au.FilePath != "" && strings.HasPrefix(filepath.Base(au.FilePath), "trae-") {
			return "traework"
		}
		if au.FilePath != "" && strings.HasPrefix(filepath.Base(au.FilePath), "qoder") {
			return "qoder"
		}
		if au.FilePath != "" && strings.HasPrefix(filepath.Base(au.FilePath), "workbuddyai-") {
			return "workbuddyai"
		}
	}
	return "workbuddy"
}

// OpenLogFile 用系统默认编辑器打开日志文件。
func (a *App) OpenLogFile() error {
	fp := filepath.Join(filepath.Dir(a.cfg.StateFile), "app.log")
	if _, err := os.Stat(fp); err != nil {
		_ = os.WriteFile(fp, []byte("(empty)\n"), 0o644)
	}
	abs, err := filepath.Abs(fp)
	if err != nil {
		return err
	}
	return platform.OpenWithTextEditor(abs)
}

// NotifyCheckin 记录自动签到结果（调度器观察器）。
func (a *App) NotifyCheckin(platformName string, r scheduler.CheckinResult) {
	log.Printf("checkin platform=%s uid=%s ok=%t msg=%s remain=%d has_remain=%t",
		platformName, r.UID, r.OK, r.Msg, r.Remain, r.HasRemain)
}

// NotifyRefresh 记录 token 刷新结果（调度器观察器）。
func (a *App) NotifyRefresh(platformName, uid string, ok bool, msg string) {
	log.Printf("refresh platform=%s uid=%s ok=%t msg=%s", platformName, uid, ok, msg)
}

// ---------------------------------------------------------------------------
// 管理 API（HTTP）
// ---------------------------------------------------------------------------

// writeJSON 写 JSON 响应。
func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

// apiError 统一错误响应。
func apiError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

// HandleAPI 注册管理 API 路由（挂到 server handler 的 /api/* 上）。
// 开启管理密码（config.admin_password 非空）时，除 /api/auth/* 外全部须先登录；
// 密码为空 = 不鉴权，此时仅允许监听环回地址（见 SetListen / SetAdminPassword）。
func (a *App) HandleAPI(mux *http.ServeMux) {
	// 登录/登出/会话探针：挂在 /api/auth/* 上（比 /api/ 更具体，不经过会话鉴权）。
	//
	// 但这两个 POST 仍必须套跨源保护：它们不鉴权，且 login 用 json.Decoder 直接解析、
	// **不看 Content-Type** ⇒ 跨站的 text/plain「简单请求」（不触发 CORS 预检）也能打进来。
	// 于是管理员访问某个恶意页面时，该页面可以故意连错 5 次密码，把管理员自己的 IP
	// 锁 5 分钟（panelLogin→allowLogin 按 RemoteAddr 计数）。属低危拒绝服务，但白送没理由。
	//
	// 语义见 net/http.CrossOriginProtection：只拒「非安全方法 + 跨源」，GET/HEAD/OPTIONS
	// 与「无 Sec-Fetch-Site / Origin 头」的请求一律放行 ⇒ 面板同源调用、curl 等非浏览器
	// 客户端、以及既有 httptest 用例都不受影响（三种情况均已实测）。
	csrf := http.NewCrossOriginProtection()
	mux.Handle("POST /api/auth/login", csrf.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.panelAuthEnabled() {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session": ""})
			return
		}
		var req struct {
			Password string `json:"password"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		token, brief, ok, msg := a.panelLogin(req.Password, clientIP(r))
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": msg})
			return
		}
		setSessionCookie(w, r, token)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session": brief})
	})))
	mux.Handle("POST /api/auth/logout", csrf.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.panelLogout(r)
		setSessionCookie(w, r, "") // 置空 + MaxAge<0 删除 cookie
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})))
	mux.HandleFunc("GET /api/auth/state", func(w http.ResponseWriter, r *http.Request) {
		// 会话探针：不返回 401，未登录时只回鉴权元信息（绝不回传 API-Key/账号/代理等
		// 已鉴权内容），供前端在首次加载时就弹出登录层。
		a.mu.Lock()
		pass, listen, version := a.cfg.AdminPass, a.cfg.Listen, Version
		a.mu.Unlock()
		// 未登录时只回鉴权元信息（结构体故意最小化：不回传 API-Key/账号/代理等任何已鉴权内容）
		authOn := strings.TrimSpace(pass) != ""
		probe := struct {
			AuthEnabled  bool   `json:"auth_enabled"`
			AuthSession  string `json:"auth_session"`
			AuthRequired bool   `json:"auth_required"`
			Version      string `json:"version"`
		}{authOn, "", requireRemoteAuth(listen), version}
		if authOn {
			if c, err := r.Cookie(sessionCookie); err == nil && a.auth.valid(c.Value, passBrief(pass)) {
				st := a.GetState() // 已持有有效会话：与 /api/state 等价
				writeJSON(w, http.StatusOK, st)
				return
			}
		}
		writeJSON(w, http.StatusOK, probe)
	})

	// 其余管理 API 统一挂到私有 mux，最后整体套一层会话鉴权中间件：
	// 路由注册代码零改动，也避免逐个 handler 漏包。
	api := http.NewServeMux()
	mux.Handle("/api/", a.guardMux(api))
	mux = api

	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.GetState())
	})
	// 桌宠的轻量实时端点：只有两个整数，供面板 3s 轮询判「有没有在干活」。
	// 不复用 /api/state（每次要重建全部账号视图）、也不用 /api/usage（R17 按月扫描，不适合高频）。
	mux.HandleFunc("GET /api/pulse", func(w http.ResponseWriter, r *http.Request) {
		var total, last int64
		if a.handler != nil {
			total, last = a.handler.Traffic()
		}
		writeJSON(w, http.StatusOK, map[string]any{"requests": total, "last_request_ms": last})
	})
	mux.HandleFunc("POST /api/login/start", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Channel string `json:"channel"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		url, err := a.StartLoginFor(req.Channel)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"auth_url":        url,
			"manual_callback": manualCallbackKind(provider.Kind(req.Channel)),
		})
	})
	// 人工回调通道（issue #98）：回调写死回环地址的渠道，浏览器与网关不同机时
	// 自动回调到不了网关。用户把地址栏里那条打不开的 URL 粘回面板即可，
	// 走与自动回调完全相同的兑换路径。
	mux.HandleFunc("POST /api/login/callback", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Channel string `json:"channel"`
			URL     string `json:"url"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		kind := provider.Kind(req.Channel)
		if !manualCallbackKind(kind) {
			apiError(w, http.StatusBadRequest, "该渠道不支持粘贴回调地址")
			return
		}
		var err error
		switch kind {
		case provider.TraeWork, provider.TraeCode:
			err = logintrae.SubmitCallbackURL(a.loginStateFP, req.URL)
		default:
			err = fmt.Errorf("该渠道暂不支持粘贴回调地址")
		}
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/login/cancel", func(w http.ResponseWriter, r *http.Request) {
		if err := a.CancelLogin(); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	// 导入型渠道（MonkeyCode）：从本机已登录的官方客户端读取凭据并写入 auths/。
	// 导入型渠道（小浣熊）：从本机已登录的官方客户端读取凭据并写入 auths/。
	// 导入型渠道（Loomy）：从本机已登录的官方客户端读取凭据并写入 auths/。
	mux.HandleFunc("POST /api/account/import_local", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Channel string `json:"channel"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		res, err := a.ImportLocalCredentials(req.Channel)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
	mux.HandleFunc("POST /api/login/glm_auto", func(w http.ResponseWriter, r *http.Request) {
		if err := a.StartGLMAutoLogin(); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /api/login/glm_auto_status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.GetGLMAutoLoginStatus())
	})
	mux.HandleFunc("POST /api/login/glm_auto_cancel", func(w http.ResponseWriter, r *http.Request) {
		if err := a.CancelGLMAutoLogin(); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/login/glm_token", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			RefreshToken string `json:"refresh_token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			apiError(w, http.StatusBadRequest, "请求体解析失败")
			return
		}
		uid, err := a.SubmitGLMToken(req.RefreshToken)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid})
	})
	mux.HandleFunc("POST /api/login/cline_key", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			APIKey string `json:"api_key"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			apiError(w, http.StatusBadRequest, "请求体解析失败")
			return
		}
		uid, warn, err := a.SubmitClineKey(req.APIKey)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid, "warning": warn})
	})
	// WPS 灵犀：粘贴 wps_sid Cookie（浏览器自动登录走通用 /api/login/start + CDP）。
	mux.HandleFunc("POST /api/login/lingxi_sid", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SID string `json:"sid"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			apiError(w, http.StatusBadRequest, "请求体解析失败")
			return
		}
		uid, warn, err := a.SubmitLingxiSID(req.SID)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid, "warning": warn})
	})
	// 豆包扫码登录（服务端申请二维码，手机 App 确认后自动拿 Cookie 并落盘）：三段式。
	mux.HandleFunc("POST /api/login/doubao_qr", func(w http.ResponseWriter, r *http.Request) {
		if err := a.StartDoubaoQRLogin(); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, a.GetDoubaoQRLoginStatus())
	})
	mux.HandleFunc("GET /api/login/doubao_qr_status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.GetDoubaoQRLoginStatus())
	})
	mux.HandleFunc("POST /api/login/doubao_qr_cancel", func(w http.ResponseWriter, r *http.Request) {
		if err := a.CancelDoubaoQRLogin(); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	// 手工粘贴 Cookie 兜底：扫码不可用（如面板打不开图片）时，用户可从浏览器
	// DevTools 复制完整 Cookie 粘进来。校验与扫码共用 SubmitDoubaoCookie。
	// 小浣熊「授权链接 + 粘贴回调」登录（A2A 同协议；登录发生在用户自选的
	// 浏览器实例，多账号互不挤登录态；无需调试端口/官方客户端）。
	mux.HandleFunc("POST /api/login/raccoon_link", func(w http.ResponseWriter, r *http.Request) {
		url, state := a.NewRaccoonAuthorizeLink()
		writeJSON(w, http.StatusOK, map[string]any{"url": url, "state": state})
	})
	mux.HandleFunc("POST /api/login/raccoon_callback", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Callback string `json:"callback"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		uid, err := a.SubmitRaccoonCallback(req.Callback)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid})
	})
	// 小浣熊「接管本机浏览器」登录（CDP 调试端口由使用者在 config.json
	// login.comate_browser_cdp 填写；适用于网关无桌面、用户浏览器在另一台机器的场景）。
	mux.HandleFunc("POST /api/login/raccoon_browser", func(w http.ResponseWriter, r *http.Request) {
		if err := a.StartRaccoonBrowserLogin(); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, a.GetRaccoonBrowserLoginStatus())
	})
	mux.HandleFunc("GET /api/login/raccoon_browser_status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.GetRaccoonBrowserLoginStatus())
	})
	mux.HandleFunc("POST /api/login/raccoon_browser_cancel", func(w http.ResponseWriter, r *http.Request) {
		if err := a.CancelRaccoonBrowserLogin(); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	// 小浣熊新手任务（首次电脑端/手机端登录奖励，各 3000 分）。
	mux.HandleFunc("GET /api/raccoon/onboarding", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.RaccoonOnboardingStatus(r.URL.Query().Get("uid")))
	})
	mux.HandleFunc("POST /api/raccoon/onboarding_claim", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			UID     string `json:"uid"`
			TaskKey string `json:"task_key"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		out, err := a.ClaimRaccoonOnboarding(req.UID, req.TaskKey)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, out)
	})

	mux.HandleFunc("POST /api/login/doubao_cookie", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Cookie string `json:"cookie"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		uid, warn, err := a.SubmitDoubaoCookie(req.Cookie)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		out := map[string]any{"ok": true, "uid": uid}
		if warn != "" {
			out["warning"] = warn
		}
		writeJSON(w, http.StatusOK, out)
	})

	mux.HandleFunc("POST /api/account/checkin", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			UID string `json:"uid"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		res, err := a.CheckinAccount(req.UID)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
	mux.HandleFunc("POST /api/account/checkin_all", func(w http.ResponseWriter, r *http.Request) {
		results := a.CheckinAll()
		writeJSON(w, http.StatusOK, map[string]any{"results": results})
	})
	mux.HandleFunc("POST /api/account/refresh", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			UID string `json:"uid"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		remain, err := a.RefreshCredits(req.UID)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"remain": remain})
	})
	mux.HandleFunc("POST /api/account/refresh_all", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.RefreshAll())
	})
	mux.HandleFunc("POST /api/account/remove", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			UID string `json:"uid"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.RemoveAccount(req.UID); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/account/disable", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			UID      string `json:"uid"`
			Disabled bool   `json:"disabled"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.DisableAccount(req.UID, req.Disabled); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/account/resource_detail", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			UID string `json:"uid"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		remain, items, expiring, _, err := a.ResourceDetail(req.UID)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		// 可用/不可用小计在服务端算好，前端只负责展示，避免两边口径漂移。
		usable, unusableSum := provider.Summarize(items)
		writeJSON(w, http.StatusOK, map[string]any{
			"remain":          remain,
			"items":           items,
			"usable_remain":   usable,
			"unusable_remain": unusableSum,
			// 临期小计与 pool 快照同源于本次响应：前端回写卡片时三个数字一起更新，
			// 避免「可用已同步、临期还是旧值」的半新半旧展示。
			"expiring_remain": expiring,
		})
	})
	mux.HandleFunc("POST /api/config/checkin_times", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Times []string `json:"times"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.SetCheckinTimes(req.Times); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("POST /api/config/expiring_days", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Days int `json:"days"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.SetExpiringDays(req.Days); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("POST /api/config/body_log", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			On bool `json:"on"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.SetBodyLog(req.On); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/config/loop_guard", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			On bool `json:"on"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.SetLoopGuard(req.On); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/config/repair_tool_pairing", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			On bool `json:"on"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.SetRepairToolPairing(req.On); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/config/listen", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Host      string  `json:"host"`
			Port      int     `json:"port"`
			AdminPass *string `json:"admin_password"` // 指针：区分「未携带」与「显式清空」
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		// 同一请求内先存密码再切监听：面板把「改成 0.0.0.0」与「填密码」合并保存，
		// 避免中间态因缺少密码而被拒。
		if req.AdminPass != nil {
			if err := a.SetAdminPassword(*req.AdminPass); err != nil {
				apiError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		if err := a.SetListen(req.Host, req.Port); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/config/admin_password", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Password string `json:"password"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.SetAdminPassword(req.Password); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/config/api_key", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Key string `json:"key"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.SetAPIKey(req.Key); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/config/autostart", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			On bool `json:"on"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.SetAutostart(req.On); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/config/model_fallback", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Rules []config.ModelFallbackRule `json:"rules"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		warns, err := a.SetModelFallback(req.Rules)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "warnings": warns})
	})
	mux.HandleFunc("POST /api/config/reasoning_efforts", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Efforts map[string]string `json:"efforts"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.SetReasoningEfforts(req.Efforts); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/config/compat", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			DefaultChannel string            `json:"default_channel"`
			MaxTokensCap   int               `json:"max_tokens_cap"`
			ModelMap       map[string]string `json:"model_map"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.SetCompat(req.DefaultChannel, req.MaxTokensCap, req.ModelMap); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/config/proxy", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Proxy       string  `json:"proxy"`         // 备用上游通道地址（空串 = 关闭）
			OczenAPIKey *string `json:"oczen_api_key"` // 指针：区分「未携带」与「显式清空」
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		key := "\u0000unset\u0000"
		if req.OczenAPIKey != nil {
			key = *req.OczenAPIKey
		}
		if err := a.SetBackupProxy(req.Proxy, key); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/config/oczen_test", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			APIKey string `json:"api_key"` // 空 = 用当前生效凭证（配置中的 key 或匿名）
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		status, body, via, err := a.TestOczenKey(req.APIKey)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "status": 0, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": status == 200 || status == 429, "status": status, "body": body, "via_backup": via})
	})
	mux.HandleFunc("POST /api/config/custom_channels", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Channels []custom.ChannelConfig `json:"channels"`
			Renames  []customRename         `json:"renames"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			apiError(w, http.StatusBadRequest, "解析请求失败："+err.Error())
			return
		}
		n, err := a.setCustomChannels(req.Channels, req.Renames)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.mu.Lock()
		saved := maskCustomChannels(a.cfg.CustomChannels) // 与 /api/state 同口径：只下发脱敏值
		a.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":       true,
			"channels": saved,
			"renamed":  n,
		})
	})
	mux.HandleFunc("POST /api/config/custom_channel_test", func(w http.ResponseWriter, r *http.Request) {
		var req custom.ChannelConfig
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			apiError(w, http.StatusBadRequest, "解析请求失败："+err.Error())
			return
		}
		if req.BaseURL == "" {
			apiError(w, http.StatusBadRequest, "base_url 不能为空")
			return
		}
		// 面板回显的 api_key 是脱敏值：测试未改动过的渠道时必须用真实密钥，否则测试恒报 401
		//（与 #117 的「探针没走同一条链路」同类）。判定不能只认「…」：脱敏格式改成长头长尾后
		// 中间是四个星号，两种都得认，因为升级瞬间浏览器里可能还渲染着旧脱敏串。
		if isMaskedKey(req.APIKey) {
			req.APIKey = a.resolveCustomKey(req.Name)
		}
		// 探测前先做端点定位（R121）：用户粘的地址常带 /chat/completions 尾巴、漏协议头，
		// 直接拼会请求一个必死地址；Discover 同时回答「哪个根是真的」。
		// 除纯 ID 外还回能力清单（R119）：前端勾选导入时直接拿这些字段写配置；
		// 上游没声明的字段保持零值/nil ⇒ 前端标「未探测」，绝不拿 1M/64k 这类猜测值冒充上游声明（R49 同口径）。
		d, err := custom.Discover(req)
		var caps []custom.ModelCap
		if d != nil {
			caps = d.Caps
		}
		ids := make([]string, 0, len(caps))
		for _, c := range caps {
			ids = append(ids, c.ID)
		}
		resp := map[string]any{"models": ids, "caps": caps} // models 保持旧形状 []string，不破既有契约
		if d != nil {
			resp["base_url"], resp["adjusted"] = d.Base, d.Adjusted
			resp["renormed"], resp["models_ok"] = d.Renormed, d.ModelsOK
			resp["chat_ok"], resp["tries"] = d.ChatOK, d.Tries
			if d.Note != "" {
				resp["note"] = d.Note
			}
		}
		if err != nil {
			resp["ok"], resp["error"] = false, err.Error()
			writeJSON(w, http.StatusOK, resp)
			return
		}
		resp["ok"] = true
		writeJSON(w, http.StatusOK, resp)
	})
	// 面板「点击复制 api-key」：明文按需单条下发，不随渠道列表/费率接口批量返回
	//（否则每次刷新面板都把全部 key 送进浏览器，抓包/历史里全都是）。
	// 口径说明：自定义渠道的 key 是**用户自己填的第三方凭据**，不是本工具的上游会话 token
	//（不变量 2 管的是后者），且本端点同其它 /api/* 一样受 cookie 会话鉴权约束（R4）。
	// 日志只记渠道名，绝不落 key 本身。
	mux.HandleFunc("POST /api/config/custom_channel_key", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			apiError(w, http.StatusBadRequest, "解析请求失败："+err.Error())
			return
		}
		key := a.resolveCustomKey(req.Name)
		if key == "" {
			apiError(w, http.StatusNotFound, fmt.Sprintf("自定义渠道 %s 不存在或未配置 api key", req.Name))
			return
		}
		log.Printf("已下发自定义渠道 %s 的 api_key 明文（面板复制）", req.Name)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "api_key": key})
	})
	mux.HandleFunc("POST /api/account/nickname", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			UID      string `json:"uid"`
			Nickname string `json:"nickname"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.SetAccountNickname(req.UID, req.Nickname); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /api/fees", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.FeesInfo())
	})
	mux.HandleFunc("POST /api/fees/refresh", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.FeesInfo())
		go a.safeGo(func() { a.RefreshPricing() })
	})
	mux.HandleFunc("GET /api/usage", func(w http.ResponseWriter, r *http.Request) {
		if a.ledger == nil {
			writeJSON(w, http.StatusOK, map[string]any{"disabled": true})
			return
		}
		days := 7
		if d, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil {
			days = d
		}
		// enrich：uid → 昵称/渠道（查 pool 状态，仅一次遍历）
		// 跳过别名渠道，否则 chOf 可能被 traecode 覆盖（同一 uid 的流水渠道标签抖动）
		nameOf := map[string]string{}
		chOf := map[string]string{}
		for _, rt := range a.runtimesSnapshot() {
			if !ownAccounts(rt) {
				continue
			}
			for _, st := range rt.Pool.List() {
				nameOf[st.UID] = st.Nickname
				chOf[st.UID] = rt.Kind.String()
			}
		}
		stats := a.ledger.Query(days, func(uid string) (string, string) { return nameOf[uid], chOf[uid] })
		writeJSON(w, http.StatusOK, stats)
	})
	mux.HandleFunc("GET /api/logs", func(w http.ResponseWriter, r *http.Request) {
		fp := filepath.Join(filepath.Dir(a.cfg.StateFile), "app.log")
		raw, _ := os.ReadFile(fp)
		lines := strings.Split(string(raw), "\n")
		if len(lines) > 300 {
			lines = lines[len(lines)-300:]
		}
		writeJSON(w, http.StatusOK, map[string]any{"lines": lines})
	})
	// 运行统计面板（web 第三个 tab）：快照 = internal/stats 引擎的实时聚合，
	// 载荷字段与 sidecar /capi/stats 对齐（前端 PR2 已按契约轮询）。
	mux.HandleFunc("GET /api/stats", func(w http.ResponseWriter, r *http.Request) {
		if a.stats == nil {
			writeJSON(w, http.StatusOK, map[string]any{"disabled": true})
			return
		}
		writeJSON(w, http.StatusOK, a.stats.Snapshot(time.Now()))
	})
	// 请求日志（最近 N 条，默认 15；rows 形状对齐 sidecar /capi/logs）
	mux.HandleFunc("GET /api/stats/logs", func(w http.ResponseWriter, r *http.Request) {
		if a.stats == nil {
			writeJSON(w, http.StatusOK, map[string]any{"rows": []any{}})
			return
		}
		limit := 15
		if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 {
			limit = n
		}
		writeJSON(w, http.StatusOK, map[string]any{"rows": a.stats.Logs(limit)})
	})
	mux.HandleFunc("POST /api/quit", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		go a.safeGo(func() { a.Quit() })
	})
}

// guardMux 会话鉴权中间件：密码为空（未启用）时原样放行，否则要求有效 cookie 会话。
// 另叠加 stdlib 的跨站请求保护（CSRF）：SameSite=Lax 已在浏览器侧拦跨站 POST，
// 这里是二次防御（非浏览器客户端无 Origin/Sec-Fetch-Site 头，不受影响）。
// 挂在内层 /api/ mux 上（/api/auth/* 由外层更具体的模式直接命中，不经过这里）。
func (a *App) guardMux(inner http.Handler) http.Handler {
	csrf := http.NewCrossOriginProtection()
	return csrf.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.panelAuthEnabled() {
			c, err := r.Cookie(sessionCookie)
			if err != nil || !a.auth.valid(c.Value, passBrief(a.adminPass())) {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "未登录或会话已过期", "need_login": true})
				return
			}
		}
		inner.ServeHTTP(w, r)
	}))
}

// setSessionCookie 下发/删除会话 cookie。
// HttpOnly 防脚本窃取（前端靠 /api/auth/state 的 auth_session 指纹判登录态，不读 cookie）；
// SameSite=Lax 挡跨站 CSRF；Secure 在 HTTPS 下自动开启（本服务默认 http，故按需）。
func setSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	c := &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil,
	}
	if token == "" {
		c.MaxAge = -1 // 删除
	}
	http.SetCookie(w, c)
}

// clientIP 取登录限流用的客户端 IP（RemoteAddr 形如 host:port）。
func clientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// ---------------------------------------------------------------------------
// 渠道费率信息（本地缓存 + 按需刷新）
// ---------------------------------------------------------------------------

// feesChannel 一个渠道在「模型列表和费率」面板中的分组数据。
type feesChannel struct {
	Channel string         `json:"channel"`
	Models  []feesModelRow `json:"models"`
	// BaseURL/APIKeyMasked 仅自定义渠道填写（R119）：面板把费率页当「模型接入点总表」用，
	// 需要在一处看全每个模型的 endpoint 与 key。key 始终是**脱敏值**（maskKey），明文由前端点「复制」
	// 时另走 POST /api/config/custom_channel_key 按需取，不随本接口批量下发。
	BaseURL      string `json:"base_url,omitempty"`
	APIKeyMasked string `json:"api_key_masked,omitempty"`
}

// feesModelRow 一行模型：来自渠道 models 列表，尽可能配上费率。
type feesModelRow struct {
	Model string `json:"model"`
	// ID 是客户端实际要填的完整模型 ID（与 /v1/models 的 id、provider.PublicModelID 同源）：
	// 普通渠道为 `<渠道>/<模型>`，上游 ID 自带命名空间的渠道（cline 的 cline-free/*）
	// 直接就是上游 ID（R59）。面板一律拿它做复制，不在前端再拼前缀（R52 的教训：
	// 拼接规则散在多处必漏）。
	ID string `json:"id"`
	// Priced 表示上游费率接口对该模型返回了可用的倍率值。
	// 注意：credits 字段缺失（如 CN 的 auto 调度器）也算未定价，
	// 不能把「缺字段解析出的 0」当成免费。
	Priced bool    `json:"priced"`
	Rate   float64 `json:"rate"`           // 倍率（Priced=false 时无意义）
	Free   bool    `json:"free"`           // 上游明确标注倍率为 0（x0.00）
	Note   string  `json:"note,omitempty"` // 促销/标签说明（已剔除颜色）
	// Color 为促销标签颜色（形如 "#FF0000"），无则空。
	Color string `json:"color,omitempty"`
	// HasContext 标记该模型的上下文窗口/最大输出是否可展示：
	// 上游接口真实返回（ContextFromAPI）或本工具手工实测（HandMeasured）均置 true。
	// false 表示无可靠数据（硬编码估算或上游不返回且未实测），前端提示「未知」而非展示数字。
	HasContext    bool  `json:"has_context"`
	ContextWindow int64 `json:"context_window,omitempty"`
	MaxTokens     int64 `json:"max_tokens,omitempty"`
	// HandMeasured 标记上述上下文值是**本工具实测**（非上游声明），前端据此加「实测」标注。
	HandMeasured bool `json:"hand_measured,omitempty"`
	// CapSource 能力/上下文数据的来源，供前端逐行如实标注（R119）：
	// "api"=上游声明、"measured"=本工具实测、"user"=面板手填、""=未声明（前端显「未探测」）。
	// 只影响展示文案，不影响路由；与自定义渠道配置里的 cap_source 同源。
	CapSource string `json:"cap_source,omitempty"`
	// 能力标记（与 /v1/models 同源），供 UI 在模型 ID 后展示图标。
	SupportsImages    bool `json:"supports_images"`
	SupportsReasoning bool `json:"supports_reasoning"`
	SupportsTools     bool `json:"supports_tools"`
	// 思考档位（issue #96，与 /v1/models 同源）：上游声明的可选档位与默认档，
	// 空表 = 上游未声明（前端不展示，不编造）。
	ReasoningEfforts       []string `json:"reasoning_efforts,omitempty"`
	DefaultReasoningEffort string   `json:"default_reasoning_effort,omitempty"`
}

// feeChannelOrderWithDynamic 返回费率表渠道顺序：静态 feeChannelOrder + 未登记的动态渠道
// （自定义渠道，R66）追加到末尾（按名排序）。仅当 modelsByKind 里确有该渠道的模型时
// 才追加，避免空渠道占位。
func feeChannelOrderWithDynamic(modelsByKind map[provider.Kind][]provider.ModelInfo) []provider.Kind {
	seen := make(map[provider.Kind]bool, len(feeChannelOrder))
	for _, k := range feeChannelOrder {
		seen[k] = true
	}
	var extra []provider.Kind
	for k, infos := range modelsByKind {
		if !seen[k] && len(infos) > 0 {
			extra = append(extra, k)
		}
	}
	if len(extra) == 0 {
		return feeChannelOrder
	}
	sort.Slice(extra, func(i, j int) bool { return extra[i] < extra[j] })
	return append(append([]provider.Kind{}, feeChannelOrder...), extra...)
}

// buildFeesChannels 以「渠道 models 列表」为基准组表：
//   - 每个渠道的模型行来自该渠道当前生效的 models（与 /v1/models 同源）；
//   - 再用该渠道费率接口返回的 model→rate 映射逐行填充；
//   - 未在费率接口中出现的模型标记 Priced=false（前端显示 unknown + tooltip）；
//   - 费率接口中多出的模型（models 列表中不存在）不展示，避免与 /v1/models 不一致。
func buildFeesChannels(modelsByKind map[provider.Kind][]provider.ModelInfo,
	pricing []provider.ModelPricing, order []provider.Kind) []feesChannel {
	// 渠道 → (model → pricing)
	byChannel := make(map[string]map[string]provider.ModelPricing)
	for _, p := range pricing {
		m := byChannel[p.Channel]
		if m == nil {
			m = make(map[string]provider.ModelPricing)
			byChannel[p.Channel] = m
		}
		m[p.Model] = p
	}
	out := make([]feesChannel, 0, len(order))
	for _, k := range order {
		// 旧 Qoder 渠道已从界面下线：不拉取/不展示其模型列表（路由保留，存量账号仍可用）
		if k == provider.Qoder {
			continue
		}
		infos := modelsByKind[k]
		if len(infos) == 0 {
			continue
		}
		prices := byChannel[k.String()]
		rows := make([]feesModelRow, 0, len(infos))
		for _, mi := range infos {
			row := feesModelRow{
				Model:         mi.ID,
				ID:            provider.PublicModelID(k, mi.ID),
				ContextWindow: mi.ContextWindow,
				MaxTokens:     mi.MaxTokens,
				// 仅上游接口返回的上下文可信；硬编码估算值不展示数字。
				// 上游声明（API）/本工具实测/用户手填均视为「有上下文可展示」；
				// 前端据 cap_source 区分来源，不把实测或手填冒充成官方值。
				HasContext:   mi.ContextFromAPI || mi.HandMeasured || mi.ContextFromUser,
				HandMeasured: mi.HandMeasured,
				CapSource:    capSourceOf(mi),
				// 能力标记与 /v1/models 同源，保证 UI 图标与接口声明一致。
				SupportsImages:    mi.SupportsImages,
				SupportsReasoning: mi.SupportsReasoning,
				SupportsTools:     mi.SupportsTools,
				// 思考档位（issue #96）与 /v1/models 同源透传
				ReasoningEfforts:       mi.ReasoningEfforts,
				DefaultReasoningEffort: mi.DefaultReasoningEffort,
			}
			if p, ok := prices[mi.ID]; ok {
				row.Priced = p.IsExplicit() // 缺倍率字段（如 auto）不算已定价
				row.Rate = p.Rate
				row.Free = p.IsExplicit() && p.Rate == 0
				row.Note = p.Note
				row.Color = p.Color
			}
			rows = append(rows, row)
		}
		// 排序：免费在前（便于发现可用免费模型），其余按倍率升序，未定价置后
		sort.SliceStable(rows, func(i, j int) bool {
			a, b := rows[i], rows[j]
			if a.Priced != b.Priced {
				return a.Priced // 已定价的排前
			}
			if a.Rate != b.Rate {
				return a.Rate < b.Rate
			}
			return a.Model < b.Model
		})
		out = append(out, feesChannel{Channel: k.String(), Models: rows})
	}
	return out
}

// FeesInfo 返回「模型列表和费率」面板数据。
// 以各渠道当前生效的模型列表为基准（与 /v1/models 同源），逐行配上费率：
// 上游未返回倍率的模型标记 priced=false，前端显示 unknown。
func (a *App) FeesInfo() map[string]any {
	a.pricingMu.Lock()
	cached := a.pricingCache
	errMsg := a.pricingErr
	stale := time.Since(a.pricingFetched) > time.Hour
	a.pricingMu.Unlock()

	// 缓存过期时后台静默刷新
	if len(cached) > 0 && stale {
		go a.safeGo(func() { a.RefreshPricing() })
	}

	// 面板秒开：模型列表只用缓存/静态兜底（不触发上游网络请求）。
	// 后台 StartPricingAutoRefresh 每 30 分钟拉新并写入缓存，用户看到的是最近一次结果。
	var modelsByKind map[provider.Kind][]provider.ModelInfo
	if a.handler != nil {
		modelsByKind = a.handler.CachedChannelModels()
	} else {
		modelsByKind = a.staticModelFallback()
	}
	if len(modelsByKind) == 0 {
		modelsByKind = a.staticModelFallback()
	}

	// 首次加载且无缓存：异步拉取费率，先展示（unknown 占位）
	if len(cached) == 0 {
		go a.safeGo(func() { a.RefreshPricing() })
	}

	// 展示顺序固定（见 feeChannelOrder；旧 Qoder 跳过），**末尾追加动态自定义渠道**（R66）。
	// 必须追加：feeChannelOrder 是静态表，自定义渠道不在其中，若不追加则
	// 面板费率表永远不出现该渠道 tab（buildFeesChannels 只遍历传入的 order）——
	// 这与 /v1/models、用量流水、运行统计的可见性不一致。按渠道名排序保证稳定顺序。
	order := feeChannelOrderWithDynamic(modelsByKind)
	channels := buildFeesChannels(modelsByKind, cached, order)
	a.applyCustomFeesMeta(&channels)

	result := map[string]any{
		"note":       "本表以各渠道实际可用模型列表为准；倍率为空的模型表示上游未返回定价（未知）。",
		"channels":   channels,
		"disclaimer": "本工具仅聚合转发，不参与定价；渠道费率以各上游官方页面为准。",
	}
	if len(cached) > 0 {
		result["cached_at"] = a.pricingFetched.Format("01-02 15:04")
	}
	if errMsg != "" {
		result["error"] = errMsg
	}
	return result
}

// capSourceOf 把 ModelInfo 的三个互斥来源位归成一个字符串，给面板逐行标注（R119）。
// 优先级 api > measured > user：同时置位时以最权威的为准（与 provider.ModelInfo 注释一致）。
func capSourceOf(mi provider.ModelInfo) string {
	switch {
	case mi.ContextFromAPI:
		return "api"
	case mi.HandMeasured:
		return "measured"
	case mi.ContextFromUser:
		return "user"
	}
	return ""
}

// applyCustomFeesMeta 给费率表里的自定义渠道补上接入点与脱敏 key（R119）。
// 抽成方法而不是内联在 FeesInfo：单测要能单独证「明文没进来、脱敏串进来了」。
// 内建渠道的 endpoint 写死在代码里，无需展示 ⇒ meta 表不命中就保持空串。
func (a *App) applyCustomFeesMeta(channels *[]feesChannel) {
	meta := a.customChannelFeesMeta()
	if len(meta) == 0 {
		return
	}
	for i := range *channels {
		if m, ok := meta[(*channels)[i].Channel]; ok {
			(*channels)[i].BaseURL = m[0]
			(*channels)[i].APIKeyMasked = m[1]
		}
	}
}

// staticModelFallback 无 handler 时的渠道→静态模型表兜底。
// app.Runtime 不带静态表（那是 server.Runtime 的字段），但**自定义渠道例外**：
// 它的 FetchModels 是「配什么返回什么」，绝不发网络请求（R66，已有测试锁死），
// 因此可以在此安全取回——否则启动早期/单测里费率页拿不到自定义渠道的行。
// 内建渠道的目录接口会打上游，绝不在这里调 ⇒ 非 Custom 渠道仍返回空。
func (a *App) staticModelFallback() map[provider.Kind][]provider.ModelInfo {
	out := map[provider.Kind][]provider.ModelInfo{}
	for _, rt := range a.runtimesSnapshot() {
		if rt == nil || !rt.Custom || rt.Upstream == nil {
			continue
		}
		if ms, err := rt.Upstream.FetchModels(nil); err == nil && len(ms) > 0 {
			out[rt.Kind] = ms
		}
	}
	return out
}

// RefreshPricing 从所有已接入渠道拉取最新定价并更新缓存。
// 并发调用会被丢弃（已有一次在跑）——启动刷新与面板「刷新」可能重叠。
func (a *App) RefreshPricing() {
	// 关闭流程中不再发起刷新：所有触发点都是 `go` 出去的，Close 之后才被调度到的那一个
	// 会做无谓的上游请求并落盘，与退出/测试目录清理抢文件（与 waitRefresh 同源纪律）。
	if a.closed.Load() {
		return
	}
	a.pricingMu.Lock()
	if a.pricingBusy {
		a.pricingMu.Unlock()
		return
	}
	a.pricingBusy = true
	a.pricingMu.Unlock()
	defer func() {
		a.pricingMu.Lock()
		a.pricingBusy = false
		a.pricingMu.Unlock()
	}()

	allPricing := make([]provider.ModelPricing, 0)
	var errs []string

	for _, rt := range a.runtimesSnapshot() {
		// 旧 Qoder 渠道已从界面下线：不再自动刷新其模型/费率（也避免无谓的 token refresh 报错日志）
		if rt == nil || rt.Pool == nil || rt.Upstream == nil || rt.Kind == provider.Qoder || len(rt.Pool.List()) == 0 {
			continue
		}
		acct := rt.Pool.Pick()
		if acct == nil {
			continue
		}
		// 先确保 token 有效。走单飞：与请求路径/credit 循环并发，同账号并发刷新会互相作废 refresh_token。
		if acct.NeedsRefresh(10 * time.Minute) {
			if err := provider.RefreshOnce(acct, func() error {
				if !acct.NeedsRefresh(10 * time.Minute) {
					return nil // 已被并发的另一次刷新刷过
				}
				if rerr := rt.Upstream.RefreshToken(acct); rerr != nil {
					return rerr
				}
				// 必须落盘：refresh token 会轮换，不写回则下次启动用的是旧 refresh token，
				// 而旧 access token 已被上游作废 → 本地 expiresAt 仍显示有效 → 卡死在 401。
				if serr := acct.SaveAtomic(); serr != nil {
					log.Printf("pricing token save failed platform=%s uid=%s err=%v", rt.Kind, acct.UID, serr)
				}
				return nil
			}); err != nil {
				errs = append(errs, fmt.Sprintf("%s: token refresh failed", rt.Kind))
				continue
			}
		}
		pricing, err := rt.Upstream.FetchModelPricing(acct)
		if err != nil {
			// 401 同样先刷新再重试一次，避免费率因过期 token 长期拉不到。
			if a.refreshIfSessionDead(rt, acct, err) {
				pricing, err = rt.Upstream.FetchModelPricing(acct)
			}
		}
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %s", rt.Kind, shortErr(err)))
			log.Printf("pricing fetch failed platform=%s err=%v", rt.Kind, err)
			continue
		}
		allPricing = append(allPricing, pricing...)
		log.Printf("pricing fetched platform=%s count=%d", rt.Kind, len(pricing))
	}

	// 排序：按渠道 + 倍率
	sort.Slice(allPricing, func(i, j int) bool {
		if allPricing[i].Channel != allPricing[j].Channel {
			return allPricing[i].Channel < allPricing[j].Channel
		}
		return allPricing[i].Rate < allPricing[j].Rate
	})

	a.pricingMu.Lock()
	a.pricingCache = allPricing
	a.pricingFetched = time.Now()
	if len(errs) > 0 {
		a.pricingErr = strings.Join(errs, "; ")
	} else {
		a.pricingErr = ""
	}
	a.pricingMu.Unlock()
	a.savePricingCache()
}

// loadPricingCache 从文件加载定价缓存。
func (a *App) loadPricingCache() {
	raw, err := os.ReadFile(a.pricingFP)
	if err != nil {
		return
	}
	var cache struct {
		Models  []provider.ModelPricing `json:"models"`
		Fetched string                  `json:"fetched"`
	}
	if err := json.Unmarshal(raw, &cache); err != nil {
		return
	}
	a.pricingMu.Lock()
	a.pricingCache = cache.Models
	if cache.Fetched != "" {
		if t, err := time.Parse(time.RFC3339, cache.Fetched); err == nil {
			a.pricingFetched = t
		}
	}
	a.pricingMu.Unlock()
}

// savePricingCache 持久化定价缓存到文件。
func (a *App) savePricingCache() {
	// 判定与写入必须同在 refreshMu 之下：先判后放锁会留下「刚判完就被 Close 置位」的窗口，
	// 而 Close 之后写文件就是「与退出/测试目录清理抢文件」的根因（见 waitRefresh 的说明）。
	// Close 的 waitRefresh 也取这把锁，所以 Close 返回之后不可能再出现这里的写入。
	a.refreshMu.Lock()
	defer a.refreshMu.Unlock()
	if a.closed.Load() {
		return // 关闭后不再落盘（见 App.closed）
	}
	a.pricingMu.Lock()
	cache := struct {
		Models  []provider.ModelPricing `json:"models"`
		Fetched string                  `json:"fetched"`
	}{
		Models:  a.pricingCache,
		Fetched: a.pricingFetched.Format(time.RFC3339),
	}
	a.pricingMu.Unlock()
	raw, err := json.MarshalIndent(cache, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(a.pricingFP, raw, 0o644)
}

// ---------------------------------------------------------------------------
// 日志
// ---------------------------------------------------------------------------

// logWriter 写日志文件。
type logWriter struct{ app *App }

func (w *logWriter) Write(p []byte) (int, error) {
	if w.app.logFile != nil {
		_, _ = w.app.logFile.Write(p)
	}
	// 运行统计：签到事件实时喂入（log 库单次 Write 即完整一行；非事件行
	// 只做至多 5 个锚定正则匹配即跳过，开销可忽略。与启动时的全量
	// RescanEventLog 按 uid|day 幂等去重，不会双计）
	if w.app.stats != nil {
		w.app.stats.ObserveLogLine(string(p))
	}
	return len(p), nil
}

// safeGo 带 panic 兜底的 goroutine 启动器。
func (a *App) safeGo(f func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("PANIC: %v", r)
			}
		}()
		f()
	}()
}

// ---------------------------------------------------------------------------
// 小工具
// ---------------------------------------------------------------------------

func normalizeMinutes(minutes []int) []int {
	seen := map[int]bool{}
	out := []int{}
	for _, m := range minutes {
		if m >= 0 && m < 24*60 && !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	sort.Ints(out)
	return out
}

// lanIP 返回非环回的出站 IPv4/IPv6 地址（如 192.168.1.5），用于监听 0.0.0.0 时
// 面板提示局域网可用的 API 地址。UDP Dial 不实际发包，仅让内核选路由；
// 无网络/全部环回时返回空串，调用方自行兑底。
func lanIP() string {
	conn, err := net.Dial("udp", "8.8.8.8:53")
	if err != nil {
		return ""
	}
	defer conn.Close()
	addr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || addr.IP == nil || addr.IP.IsLoopback() {
		return ""
	}
	return addr.IP.String()
}

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format("01-02 15:04")
}

// fmtTimeMap 模型级冷却 map 的时间格式化（仅保留未过期条目；空 map 返回 nil 以便 omitempty）。
func fmtTimeMap(m map[string]time.Time) map[string]string {
	if len(m) == 0 {
		return nil
	}
	now := time.Now()
	out := make(map[string]string, len(m))
	for model, t := range m {
		if t.After(now) {
			out[model] = fmtTime(t)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func shortUID(uid string) string {
	if len(uid) <= 10 {
		return uid
	}
	return uid[:10] + "…"
}

func shortErr(err error) string {
	s := strings.TrimSpace(err.Error())
	if len(s) > 120 {
		return s[:120]
	}
	return s
}
