import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { api, setOnUnauthorized } from './api.js';
import { shortUid, isWildcardHost } from './format.js';
import { noExplicitCheckin, chLabel, isPasteKey, hasWebLogin, USAGE_DAYS_KEY, USAGE_DAYS_VALID } from './constants.js';
import { reveal, magnetic } from './anim.js';
import Accounts from './components/Accounts.jsx';
import Usage from './components/Usage.jsx';
import Stats from './components/Stats.jsx';
import Fees from './components/Fees.jsx';
import Settings from './components/Settings.jsx';
import LoginFlow from './components/LoginFlow.jsx';
import { AdminLogin, Confirm, Rename, Toast, Help, About } from './components/Misc.jsx';

// Paper 主题：选择记忆在 localStorage，不触碰任何业务逻辑。
// 按钮文字「纸」/「原」即当前动作（点下去会变成什么），不是当前状态。
function useTheme() {
  const [theme, setTheme] = useState(() => {
    try { return localStorage.getItem('ww-theme') || 'auto'; } catch (e) { return 'auto'; }
  });
  useEffect(() => {
    if (theme === 'paper') document.documentElement.dataset.theme = 'paper';
    else delete document.documentElement.dataset.theme;
  }, [theme]);
  const toggle = () => {
    const next = document.documentElement.dataset.theme === 'paper' ? 'auto' : 'paper';
    try { localStorage.setItem('ww-theme', next); } catch (e) {}
    setTheme(next);
    // 图表取色来自 CSS 变量，需用量面板重画（首屏无监听者，故只在手动切换时派发）
    window.dispatchEvent(new Event('ww-theme-change'));
  };
  return [theme, toggle];
}

// 复制到剪贴板；navigator.clipboard 在非安全上下文不可用，降级 execCommand。
async function copyText(text, label, toast) {
  try {
    await navigator.clipboard.writeText(text);
    toast(`${label}已复制到剪贴板`);
  } catch (e) {
    const ta = document.createElement('textarea');
    ta.value = text;
    ta.style.position = 'fixed';
    ta.style.opacity = '0';
    document.body.appendChild(ta);
    ta.select();
    try {
      document.execCommand('copy');
      toast(`${label}已复制到剪贴板`);
    } catch (err) {
      toast('复制失败，请手动复制');
    }
    document.body.removeChild(ta);
  }
}

// 顶栏外壳。登录态与非登录态共用同一份实现 —— 主题按钮（纸/原）在两种状态下都必须存在。
// 无 state 时各字段留空但仍渲染出结构，与 vanilla「静态 DOM 先在场、数据后填」的表现一致。
function NavShell({ state, theme, toggleTheme, onSettings, onHelp, onAbout, onCopy, disabled }) {
  const wildcard = state ? isWildcardHost(state.listen_host) : false;
  const host = state ? (wildcard ? (state.lan_ip || '127.0.0.1')
    : (state.listen_host === 'localhost' ? '127.0.0.1' : state.listen_host)) : '';
  const apiURL = state ? `http://${host}:${state.listen_port}/v1` : '';
  const keyText = state ? (state.api_key === '' ? '（无鉴权）' : state.api_key) : '';
  // 顶栏不全文展示密钥（防旁人瞟屏）：中间省略，完整值留在 data-key 供点击复制。
  const keyShown = state && state.api_key
    ? (state.api_key.length <= 14 ? state.api_key : state.api_key.slice(0, 6) + '…' + state.api_key.slice(-4))
    : keyText;
  return (
    <nav className="topbar">
      <div className="topbar-inner">
        <div className="brand">
          <img className="logo" src={import.meta.env.BASE_URL + "logo64.png"} alt="logo" onError={(e) => { e.currentTarget.style.display = 'none'; }} />
          <div className="brand-text">
            <div className="title">cy-work <span className="ver" id="ver">{state ? `v${state.version}` : ''}</span></div>
            <div className="sub" id="serverLine">{state ? (state.running ? '服务运行中' : '服务未启动') : ''}</div>
          </div>
        </div>
        <div className="top-info">
          <div className="info-cell">
            <span className="info-label">OpenAI接口</span>
            <code className="info-value" id="apiAddr"
                  title={state ? (wildcard ? '监听 0.0.0.0（所有网卡），局域网可用；点击复制' : '点击复制地址；进入设置修改') : ''}
                  onClick={() => { if (state && !disabled) onCopy(apiURL, 'OpenAI 接口地址'); }}>
              <span className="val">{apiURL}</span>
            </code>
          </div>
          <div className="info-cell">
            <span className="info-label">API-Key</span>
            <code className="info-value" id="apiKeyDisplay" data-key={keyText} title="点击复制完整密钥；进入设置修改"
                  onClick={() => {
                    if (!state || disabled) return;
                    if (keyText === '（无鉴权）') { onCopy(null, 'API-Key'); return; }
                    onCopy(keyText, 'API-Key');
                  }}>
              <span className="val">{keyShown}</span>
            </code>
          </div>
        </div>
        <div className="top-icons">
          <span className="icon-link gear" id="btnSettings" title="设置" onClick={() => { if (!disabled) onSettings(); }}>⚙</span>
          <span className="icon-link" id="btnTheme"
                title={theme === 'paper' ? '恢复默认主题' : '切换 Paper（象牙纸感）主题'}
                onClick={toggleTheme}>{theme === 'paper' ? '原' : '纸'}</span>
          <span className="icon-link" id="btnHelp" title="帮助" onClick={() => { if (!disabled) onHelp(); }}>?</span>
          <span className="icon-link" id="btnAbout" title="关于" onClick={() => { if (!disabled) onAbout(); }}>i</span>
        </div>
      </div>
    </nav>
  );
}

export default function App() {
  const [state, setState] = useState(null);
  const [fees, setFees] = useState(null);
  const [loginOpen, setLoginOpen] = useState(false);
  const [loginMsg, setLoginMsg] = useState('');
  const [authSession, setAuthSession] = useState('');
  const [toastText, setToastText] = useState('');
  const [confirmBox, setConfirmBox] = useState(null);
  const [renameBox, setRenameBox] = useState(null);
  const [showFees, setShowFees] = useState(false);
  const [showSettings, setShowSettings] = useState(false);
  const [showHelp, setShowHelp] = useState(false);
  const [showAbout, setShowAbout] = useState(false);
  const [mainTab, setMainTab] = useState('accounts');
  // 用量区间记忆：初值现读 localStorage（隐私模式/被禁用时静默回退默认 7，不阻塞渲染）。
  const [usageDays, setUsageDays] = useState(() => {
    try {
      const v = parseInt(localStorage.getItem(USAGE_DAYS_KEY) || '', 10);
      return USAGE_DAYS_VALID.includes(v) ? v : 7;
    } catch { return 7; }
  });
  const pickUsageDays = (d) => {
    setUsageDays(d);
    try { localStorage.setItem(USAGE_DAYS_KEY, String(d)); } catch { /* 存不下不影响本次切换 */ }
  };
  const [usageNonce, setUsageNonce] = useState(0);
  const [sinceText, setSinceText] = useState('');
  const [busy, setBusy] = useState({ refreshAll: false, checkinAll: false, refreshFees: false });
  const [flow, setFlow] = useState({ confirm: null, pending: null, glm: null, cline: null, doubao: null, lingxi: null, raccoon: null, raccoonOnboarding: null });

  const [theme, toggleTheme] = useTheme();
  const knownUids = useRef(new Set());
  const hadData = useRef(false);
  const toastTimer = useRef(null);
  const sectionRef = useRef(null);
  const actionsRef = useRef(null);

  const toast = useCallback((msg) => {
    setToastText(msg);
    clearTimeout(toastTimer.current);
    toastTimer.current = setTimeout(() => setToastText(''), 3000);
  }, []);

  // 已渲染过面板数据时不再只盖一层遮罩，而是整页重载：彻底清掉 DOM/内存里的账号与密钥
  // （登出或会话失效后残留展示不安全）。首次加载（state 为 null）不重载，避免死循环。
  const showLogin = useCallback((msg) => {
    const prev = hadData.current;
    hadData.current = false;
    setState(null);
    if (prev) { location.reload(); return; }
    setLoginMsg(msg || '');
    setLoginOpen(true);
  }, []);

  useEffect(() => { setOnUnauthorized(() => showLogin()); }, [showLogin]);

  const loadState = useCallback(async () => {
    const s = await api('/api/state');
    // 账号数据已变（刷新/签到/增删），明细缓存随之失效，避免 tooltip 展示旧余额。
    setState(s);
    hadData.current = true;
    if (window.Pet) window.Pet.sync(s.accounts); // 桌宠：观感层，判空即可，不参与业务
    return s;
  }, []);

  const loadFees = useCallback(async () => {
    try { setFees(await api('/api/fees')); } catch (e) { /* 费率接口失败不阻塞 */ }
  }, []);

  async function refreshFees() {
    setBusy((b) => ({ ...b, refreshFees: true }));
    try {
      await api('/api/fees/refresh', {});
      setFees(await api('/api/fees'));
      toast('模型列表和费率已刷新');
    } catch (e) { toast(e.message); } finally {
      setBusy((b) => ({ ...b, refreshFees: false }));
    }
  }

  // 初始化：会话探针（不返回 401）——未登录状态下只拉这接口，避免控制台报错
  useEffect(() => {
    (async () => {
      try {
        const st = await api('/api/auth/state');
        if (st.auth_enabled && !st.auth_session) { showLogin(); return; }
        setAuthSession(st.auth_session || '');
      } catch (e) { /* 探针失败走下面的常规加载（如代理拦截） */ }
      loadState();
      loadFees();
    })();
  }, []);

  // 动效初始化（仅视觉层，不新增交互）
  useEffect(() => {
    if (!state || !sectionRef.current) return;
    reveal(sectionRef.current);
    sectionRef.current.querySelectorAll('.panel-actions .btn, .panel-actions-wrap .btn').forEach(magnetic);
  }, [state ? state.version : null]);

  async function ensureSession(msg) {
    try {
      const st = await api('/api/auth/state');
      if (st.auth_enabled && !st.auth_session) { showLogin(msg); return; }
      setAuthSession(st.auth_session || '');
    } catch (e) { showLogin(msg); return; }
    await loadState();
  }

  async function submitLogin(pass) {
    try {
      const r = await api('/api/auth/login', { password: pass });
      setAuthSession(r.session || '');
      setLoginOpen(false);
      setLoginMsg('');
      await loadState();
      await loadFees();
    } catch (e) {
      setLoginMsg(e.message);
    }
  }

  async function logout(msg) {
    try { await api('/api/auth/logout', {}); } catch (e) { /* 会话已失效也继续收敛到登录层 */ }
    setAuthSession('');
    showLogin(msg || '已退出登录');
  }

  // ---------- 账号操作 ----------
  async function checkin(uid) {
    try {
      const r = await api('/api/account/checkin', { uid });
      // 未达成且可重试（活动尚未创建/上游瞬时故障）：说明会在签到窗口内自动重试，
      // 避免用户看到「无可用签到活动」误以为失败。
      if (!r.ok && r.retryable) toast(`暂未领到：${r.msg}（10:00–12:00 窗口内会自动重试）`);
      else toast(r.ok ? `签到成功：${r.msg}（剩余 ${r.remain}）` : `签到：${r.msg}`);
      loadState();
    } catch (e) { toast(e.message); }
  }

  async function refreshOne(uid) {
    try {
      const r = await api('/api/account/refresh', { uid });
      toast(`刷新成功：剩余积分 ${r.remain}`);
      loadState();
    } catch (e) { toast(e.message); }
  }

  function toggleDisable(uid, currentlyDisabled) {
    const action = currentlyDisabled ? '启用' : '停用';
    askConfirm(`确定${action}该账号？${currentlyDisabled ? '' : '停用后路由不会分配给该账号。'}`, async () => {
      try {
        await api('/api/account/disable', { uid, disabled: !currentlyDisabled });
        toast(`账号已${action}`);
        loadState();
      } catch (e) { toast(e.message); }
    });
  }

  function removeAcct(uid) {
    askConfirm('确定删除该账号？删除后需重新登录。', async () => {
      try {
        await api('/api/account/remove', { uid });
        toast('账号已删除');
        loadState();
      } catch (e) { toast(e.message); }
    });
  }

  async function checkinAll() {
    setBusy((b) => ({ ...b, checkinAll: true }));
    try {
      const r = await api('/api/account/checkin_all', {});
      const results = r.results || [];
      const ok = results.filter((x) => x.ok).length;
      const pending = results.filter((x) => !x.ok && x.retryable).length;
      const skip = ((state && state.accounts) || []).filter((a) => noExplicitCheckin(a.group)).length;
      const total = results.length + skip;
      const parts = [skip ? `成功 ${ok} / ${total}（${skip} 个无签到活动跳过）` : `成功 ${ok} / 共 ${total}`];
      if (pending) parts.push(`${pending} 个未领到将在窗口内自动重试`);
      toast(`批量签到完成：${parts.join('；')}`);
      loadState();
    } catch (e) { toast(e.message); } finally {
      setBusy((b) => ({ ...b, checkinAll: false }));
    }
  }

  async function refreshAll() {
    setBusy((b) => ({ ...b, refreshAll: true }));
    try {
      const r = await api('/api/account/refresh_all', {});
      toast(r.busy ? '已有刷新任务进行中' : `积分刷新完成：成功 ${r.ok} / 失败 ${r.failed}`);
      loadState();
    } catch (e) { toast(e.message); } finally {
      setBusy((b) => ({ ...b, refreshAll: false }));
    }
  }

  function askConfirm(msg, onOk) { setConfirmBox({ msg, onOk }); }

  // ---------- 显示名 ----------
  function openRename(uid, currentName) {
    if (uid === 'oczen-anon') { toast('OpenCodeZen 匿名通道账号不可改名'); return; }
    setRenameBox({ uid, name: currentName, isDefault: currentName === shortUid(uid) });
  }

  async function saveRename(nickname) {
    if (!renameBox) return;
    if (!nickname) { toast('显示名不能为空'); return; }
    try {
      await api('/api/account/nickname', { uid: renameBox.uid, nickname });
      toast('显示名已更新');
      setRenameBox(null);
      loadState();
    } catch (e) { toast(e.message); }
  }

  // ---------- 添加账号（标准 OAuth 式） ----------
  const loginPoll = useRef(null);
  function stopLoginPoll() { if (loginPoll.current) { clearInterval(loginPoll.current); loginPoll.current = null; } }

  // ④ 粘贴型（Cline）：Key 的创建动作发生在 app.cline.bot 网页里，本工具无法代劳，
  //    所以这条没有轮询/回调，只有一次「验证 + 落盘」（后端只调 /api-keys，零 token 消耗）。
  function promptLogin(channel) {
    // 豆包 / 灵犀 / 小浣熊各有专用弹层（扫码 / 双路径 / 授权链接），不走通用确认弹层。
    if (channel === 'doubao') { openDoubaoDialog(); return; }
    if (channel === 'lingxi') { promptLingxi(); return; }
    if (channel === 'raccoon') { promptRaccoon(); return; }
    if (isPasteKey(channel)) {
      setFlow((f) => ({ ...f, cline: { key: '', err: '', busy: false } }));
      return;
    }
    setFlow((f) => ({ ...f, confirm: { channel } }));
  }

  async function submitClineKey(rawKey) {
    const key = (rawKey || '').trim();
    if (!key) { setFlow((f) => f.cline ? { ...f, cline: { ...f.cline, err: '请粘贴 API Key（sk_ 开头）' } } : f); return; }
    setFlow((f) => ({ ...f, cline: { ...f.cline, busy: true, err: '验证中…' } }));
    try {
      const r = await api('/api/login/cline_key', { api_key: key });
      setFlow((f) => ({ ...f, cline: null }));
      // 同账号多把 Key 共享一份额度（官方按 …UsageCostUSDPerUser 计），
      // 这条告警必须透出——吞掉它就等于默许用户在一个账号下堆 Key 以为能翻倍额度。
      // ⚠️ 不能写成连续两次 toast()：同一 tick 内后者覆盖前者，React 只渲染最后一个值，
      //    告警等于从未出现（上游 vanilla 的连续两句 toast 同样中招）。合并成一条才送得到。
      toast(r && r.warning ? `Cline 账号已添加。${r.warning}` : 'Cline 账号已添加');
      await loadState();
      await loadFees();
    } catch (e) {
      setFlow((f) => f.cline ? { ...f, cline: { ...f.cline, busy: false, err: e.message || '验证失败' } } : f);
    }
  }

  // 导入型渠道（monkeycode / raccoon / loomy）：凭据只在本机已登录的官方客户端里，
  // 没有授权 URL，直接打 /api/account/import_local（后端 internal/app/import_local.go）。
  // 后端可能返回「已降级」的 note（如官方客户端未装/未登录），必须透出而不是吞掉。
  async function importLocal(channel) {
    setFlow((f) => ({ ...f, confirm: null }));
    try {
      const r = await api('/api/account/import_local', { channel });
      toast(`已导入 ${chLabel(channel)} 账号 ${r.uid || ''}${r.note ? '（' + r.note + '）' : ''}`);
      await loadState();
      refreshFees();
    } catch (e) { toast(e.message); }
  }

  async function startLogin(channel) {
    try {
      const r = await api('/api/login/start', { channel });
      const url = r.auth_url;
      if (!url) { toast('无法获取登录链接'); return; }
      setFlow((f) => ({ ...f, confirm: null, pending: {
        channel, url, web: hasWebLogin(channel), manual: !!r.manual_callback, manualURL: '', manualBusy: false,
      } }));
      // 网页版登录渠道（小浣熊 R44）：浏览器由后端拉起（独立 profile + CDP 调试端口），
      // 这里不能再 window.open —— 那会在用户日常浏览器里多开一个没有调试端口的标签页，
      // 后端根本捕获不到，用户却以为已经在「按指示登录」了。
      if (!hasWebLogin(channel)) window.open(url, '_blank', 'noopener,noreferrer');
      stopLoginPoll();
      loginPoll.current = setInterval(async () => {
        try {
          const st = await api('/api/state');
          if (!st.login_busy) {
            stopLoginPoll();
            setFlow((f) => ({ ...f, pending: null }));
            toast('登录完成，正在同步账号…');
            await loadState();
            refreshFees();
          }
        } catch (e) { /* 忽略 */ }
      }, 3000);
    } catch (e) { toast(e.message); }
  }

  // submitManual 粘贴回调地址（远程/局域网登录的兜底通道，issue #98）。
  async function submitManual() {
    const p = flow.pending;
    if (!p) return;
    const raw = (p.manualURL || '').trim();
    if (!raw) { toast('请粘贴登录完成后浏览器地址栏里的完整 URL'); return; }
    setFlow((f) => ({ ...f, pending: { ...f.pending, manualBusy: true } }));
    try {
      await api('/api/login/callback', { channel: p.channel, url: raw });
      toast('回调地址已提交，正在兑换登录态…');
      setFlow((f) => ({ ...f, pending: { ...f.pending, manualBusy: false, manualURL: '' } }));
    } catch (e) {
      setFlow((f) => ({ ...f, pending: { ...f.pending, manualBusy: false } }));
      toast(e.message);
    }
  }

  async function cancelLogin() {
    try {
      await api('/api/login/cancel', {});
      stopLoginPoll();
      setFlow((f) => ({ ...f, pending: null }));
      toast('登录已取消');
    } catch (e) { toast(e.message); }
  }

  // ---------- 智谱清言：CDP 自动捕获 Cookie，手工粘贴为兜底 ----------
  const glmPoll = useRef(null);
  const glmTimer = useRef(null);
  function stopGLMPoll() { if (glmPoll.current) { clearInterval(glmPoll.current); glmPoll.current = null; } }

  function startGLMLogin() {
    setFlow((f) => ({ ...f, glm: { status: '正在启动浏览器…', error: '', manualOpen: false, token: '', validating: false } }));
    api('/api/login/glm_auto', {})
      .then(() => {
        setFlow((f) => f.glm ? { ...f, glm: { ...f.glm, status: '浏览器已打开，请在其中登录智谱清言…' } } : f);
        glmPoll.current = setInterval(async () => {
          try {
            const st = await api('/api/login/glm_auto_status');
            if (st.status === 'success') {
              stopGLMPoll();
              toast('智谱清言账号已添加');
              await loadState();
              refreshFees();
              setFlow((f) => f.glm ? { ...f, glm: { ...f.glm, status: `✅ 已添加账号：${st.nickname || st.uid}` } } : f);
              glmTimer.current = setTimeout(() => setFlow((f) => ({ ...f, glm: null })), 1200);
            } else if (st.status === 'failed') {
              stopGLMPoll();
              setFlow((f) => f.glm ? { ...f, glm: { ...f.glm, status: '', error: (st.error || '登录失败') + '（可展开下方手工方式）', manualOpen: true } } : f);
            } else if (st.status === 'cancelled' || st.status === 'idle') {
              stopGLMPoll();
            }
          } catch (e) { /* 忽略瞬时错误 */ }
        }, 2000);
      })
      .catch((e) => {
        setFlow((f) => f.glm ? { ...f, glm: { ...f.glm, status: '', error: (e.message || '启动失败') + '（可展开下方手工方式）', manualOpen: true } } : f);
      });
  }

  function cancelGLMLogin() {
    stopGLMPoll();
    clearTimeout(glmTimer.current);
    api('/api/login/glm_auto_cancel', {}).catch(() => {});
    setFlow((f) => ({ ...f, glm: null }));
  }

  async function submitGLMToken(token) {
    const t = (token || '').trim();
    if (!t) { setFlow((f) => ({ ...f, glm: { ...f.glm, error: '请粘贴 refresh_token' } })); return; }
    setFlow((f) => ({ ...f, glm: { ...f.glm, validating: true, error: '验证中…' } }));
    try {
      await api('/api/login/glm_token', { refresh_token: t });
      stopGLMPoll();
      setFlow((f) => ({ ...f, glm: null }));
      toast('智谱清言账号已添加');
      await loadState();
      refreshFees();
    } catch (e) {
      setFlow((f) => ({ ...f, glm: { ...f.glm, validating: false, error: e.message || '验证失败' } }));
    }
  }

  // ---------- 豆包：服务端申请二维码 + 手机 App 扫码，手工 Cookie 兜底 ----------
  // 二维码由后端向豆包 passport 申请并自己换登录态 —— 全程不需要本机浏览器/桌面客户端，
  // WSL / NAS / systemd 部署同样可用。前端只做「申请 → 1.5s 轮询 → 成功/失败」。
  const doubaoPoll = useRef(null);
  const raccoonBrowserPoll = useRef(null);
  const doubaoTimer = useRef(null);
  function stopDoubaoPoll() { if (doubaoPoll.current) { clearInterval(doubaoPoll.current); doubaoPoll.current = null; } }
  function clearDoubaoTimer() { clearTimeout(doubaoTimer.current); doubaoTimer.current = null; }

  // 把 status 响应合并进弹层状态：二维码换新、扫码进度、失败原因。
  // 只在字段真的存在时覆盖，避免响应缺字段把已有二维码/提示清空。
  function applyDoubaoStatus(st) {
    if (!st) return;
    setFlow((f) => {
      if (!f.doubao) return f;
      const next = { ...f.doubao };
      if (st.qr) next.qr = st.qr;
      if (st.state) next.state = st.state;
      if (st.state === 'scanned') next.status = st.hint || '已扫码，请在手机上确认登录';
      else if (st.state === 'pending') next.status = '用手机豆包 App「扫一扫」扫描二维码';
      else if (st.state === 'success') next.status = `✅ 已添加账号${st.uid ? `：${st.uid}` : ''}`;
      if (st.state === 'failed') {
        next.status = '';
        next.err = st.error || '登录失败';
        next.manualOpen = true;
      }
      return { ...f, doubao: next };
    });
  }

  // startDoubaoQr 申请（或重新申请）一张二维码并开始轮询扫码状态。
  function startDoubaoQr() {
    stopDoubaoPoll();
    clearDoubaoTimer();
    setFlow((f) => (f.doubao ? {
      ...f,
      doubao: { ...f.doubao, state: 'pending', qr: '', status: '正在申请二维码…', err: '', busy: false },
    } : f));
    api('/api/login/doubao_qr', {})
      .then((st) => {
        applyDoubaoStatus(st);
        // 申请请求本身回了 failed（HTTP 200 + state=failed）：不启动轮询，直接展开手工方式。
        if (st && st.state === 'failed') return;
        startDoubaoPoll();
      })
      .catch((e) => {
        setFlow((f) => (f.doubao ? {
          ...f,
          doubao: {
            ...f.doubao, state: 'failed', qr: '', status: '',
            err: (e.message || '申请二维码失败') + '（可用下方手工粘贴 Cookie）',
            manualOpen: true,
          },
        } : f));
      });
  }

  function startDoubaoPoll() {
    stopDoubaoPoll();
    doubaoPoll.current = setInterval(async () => {
      try {
        const st = await api('/api/login/doubao_qr_status');
        applyDoubaoStatus(st);
        if (!st) return;
        if (st.state === 'success') {
          stopDoubaoPoll();
          toast('豆包账号已添加');
          await loadState();
          refreshFees();
          clearDoubaoTimer();
          doubaoTimer.current = setTimeout(() => {
            stopDoubaoPoll();
            setFlow((f) => ({ ...f, doubao: null }));
          }, 1200);
        } else if (st.state === 'failed' || st.state === 'cancelled' || st.state === 'idle') {
          stopDoubaoPoll();
        }
      } catch (e) { /* 忽略瞬时错误 */ }
    }, 1500);
  }

  function openDoubaoDialog() {
    stopDoubaoPoll();
    clearDoubaoTimer();
    setFlow((f) => ({
      ...f,
      // 每次打开都重置：不带上一次的二维码/Cookie/错误
      doubao: { state: 'pending', qr: '', status: '正在申请二维码…', err: '', manualOpen: false, cookie: '', busy: false },
    }));
    startDoubaoQr();
  }

  // closeDoubaoDialog：cancel=true 时通知后端取消进行中的扫码会话
  // （没有进行中的会话时后端回 400，属正常情况，静默即可）。
  function closeDoubaoDialog(cancel) {
    stopDoubaoPoll();
    clearDoubaoTimer();
    setFlow((f) => ({ ...f, doubao: null }));
    if (cancel) api('/api/login/doubao_qr_cancel', {}).catch(() => {});
  }

  // 手工粘贴 Cookie：与扫码走后端同一条校验/落盘通道。
  async function submitDoubaoCookie(rawCookie) {
    const cookie = (rawCookie || '').trim();
    if (!cookie) {
      setFlow((f) => (f.doubao ? { ...f, doubao: { ...f.doubao, err: '请粘贴豆包网页版的完整 Cookie（须含 sessionid）' } } : f));
      return;
    }
    setFlow((f) => (f.doubao ? { ...f, doubao: { ...f.doubao, busy: true, err: '' } } : f));
    try {
      const r = await api('/api/login/doubao_cookie', { cookie });
      stopDoubaoPoll();
      clearDoubaoTimer();
      setFlow((f) => ({ ...f, doubao: null }));
      // warning（如 Cookie 里缺可选字段）必须透出；合并成一条 toast —— 连续两次 toast
      // 在同一 tick 内会互相覆盖，告警等于从未出现（与 Cline 同一条教训）。
      toast(r && r.warning ? `豆包账号已添加。${r.warning}` : '豆包账号已添加');
      await loadState();
      refreshFees();
    } catch (e) {
      setFlow((f) => (f.doubao ? { ...f, doubao: { ...f.doubao, busy: false, err: e.message || '验证失败' } } : f));
    }
  }

  const doubaoView = flow.doubao ? {
    ...flow.doubao,
    setCookie: (v) => setFlow((f) => (f.doubao ? { ...f, doubao: { ...f.doubao, cookie: v } } : f)),
    toggleManual: () => setFlow((f) => (f.doubao ? { ...f, doubao: { ...f.doubao, manualOpen: !f.doubao.manualOpen } } : f)),
  } : null;

  // ---------- WPS 灵犀：浏览器登录（CDP 捕获 wps_sid）或手工粘贴 ----------
  function promptLingxi() {
    setFlow((f) => ({ ...f, lingxi: { sid: '', err: '', busy: false } }));
  }

  function closeLingxi() { setFlow((f) => ({ ...f, lingxi: null })); }

  // 后端只做「灵犀侧 plans 验证 + 落盘」，零智点消耗；验证阶段就能发现
  // 「灵犀侧未开通」（UserUnauthorized）。warning 语义：同账号重复添加不扩智点。
  async function submitLingxiSID(rawSid) {
    const sid = (rawSid || '').trim();
    if (!sid) {
      setFlow((f) => (f.lingxi ? { ...f, lingxi: { ...f.lingxi, err: '请粘贴 wps_sid Cookie' } } : f));
      return;
    }
    setFlow((f) => (f.lingxi ? { ...f, lingxi: { ...f.lingxi, busy: true, err: '' } } : f));
    try {
      const r = await api('/api/login/lingxi_sid', { sid });
      setFlow((f) => ({ ...f, lingxi: null }));
      toast(r && r.warning ? `WPS 灵犀账号已添加。${r.warning}` : 'WPS 灵犀账号已添加');
      await loadState();
      refreshFees();
    } catch (e) {
      setFlow((f) => (f.lingxi ? { ...f, lingxi: { ...f.lingxi, busy: false, err: e.message || '验证失败' } } : f));
    }
  }

  const lingxiView = flow.lingxi ? {
    ...flow.lingxi,
    setSid: (v) => setFlow((f) => (f.lingxi ? { ...f, lingxi: { ...f.lingxi, sid: v } } : f)),
  } : null;

  // ---------- 小浣熊：授权链接 + 粘贴回调登录 / CDP 浏览器接管 / 新手任务 ----------
  // 授权链接登录（AGENTS.md R181，上游 v2.15.2）：一次性的授权页 URL 粘到**任意浏览器实例**
  // （无桌面环境也能用），登录后把 office-raccoon:// 深链（或浏览器 Cookie 里的 xhx_token）
  // 粘回来提交。另有两条可选路径：CDP 接管已运行的浏览器（config login.comate_browser_cdp），
  // 与「从客户端导入」（保留）。
  function promptRaccoon() {
    setFlow((f) => ({ ...f, raccoon: {
      link: null, // 已生成的授权链接 {url, state}
      callback: '',
      err: '',
      busy: false,
      browser: null, // {state, error?, uid?, nickname?} 浏览器接管登录状态
      browserBusy: false,
    } }));
  }

  function closeRaccoon() {
    const b = flow.raccoon && flow.raccoon.browser;
    if (b && b.state === 'pending') {
      api('/api/login/raccoon_browser_cancel', {}).catch(() => {});
    }
    setFlow((f) => ({ ...f, raccoon: null }));
  }

  async function newRaccoonLink() {
    setFlow((f) => (f.raccoon ? { ...f, raccoon: { ...f.raccoon, err: '', busy: true } } : f));
    try {
      const r = await api('/api/login/raccoon_link', {});
      setFlow((f) => (f.raccoon ? { ...f, raccoon: { ...f.raccoon, link: { url: r.url, state: r.state }, busy: false } } : f));
    } catch (e) {
      setFlow((f) => (f.raccoon ? { ...f, raccoon: { ...f.raccoon, busy: false, err: e.message || '生成授权链接失败' } } : f));
    }
  }

  async function submitRaccoonCallback(raw) {
    const cb = (raw || '').trim();
    if (!cb) {
      setFlow((f) => (f.raccoon ? { ...f, raccoon: { ...f.raccoon, err: '请粘贴登录后跳转的 office-raccoon:// 回调地址，或浏览器 Cookie 里的 xhx_token 值' } } : f));
      return;
    }
    setFlow((f) => (f.raccoon ? { ...f, raccoon: { ...f.raccoon, busy: true, err: '' } } : f));
    try {
      const r = await api('/api/login/raccoon_callback', { callback: cb });
      setFlow((f) => ({ ...f, raccoon: null }));
      toast(`小浣熊账号已添加${r && r.uid ? ' ' + r.uid : ''}`);
      await loadState();
      refreshFees();
    } catch (e) {
      setFlow((f) => (f.raccoon ? { ...f, raccoon: { ...f.raccoon, busy: false, err: e.message || '提交失败' } } : f));
    }
  }

  async function startRaccoonBrowser() {
    setFlow((f) => (f.raccoon ? { ...f, raccoon: { ...f.raccoon, err: '', browserBusy: true } } : f));
    try {
      const st = await api('/api/login/raccoon_browser', {});
      setFlow((f) => (f.raccoon ? { ...f, raccoon: { ...f.raccoon, browser: st, browserBusy: false } } : f));
      // 轮询登录状态（接管用户已在跑的浏览器，用户在其标签页里登录，完成后由
      // 状态接口回传成功 —— 不经 /api/state 的 login_busy 那条链）。
      if (raccoonBrowserPoll.current) clearInterval(raccoonBrowserPoll.current);
      raccoonBrowserPoll.current = setInterval(async () => {
        try {
          const s2 = await api('/api/login/raccoon_browser_status');
          setFlow((f) => (f.raccoon ? { ...f, raccoon: { ...f.raccoon, browser: s2 } } : f));
          if (s2.state !== 'pending') {
            clearInterval(raccoonBrowserPoll.current);
            raccoonBrowserPoll.current = null;
            if (s2.state === 'success') {
              toast(`小浣熊账号已添加${s2.uid ? ' ' + s2.uid : ''}`);
              await loadState();
              refreshFees();
            }
          }
        } catch (e) { /* 忽略轮询错误 */ }
      }, 2000);
    } catch (e) {
      setFlow((f) => (f.raccoon ? { ...f, raccoon: { ...f.raccoon, browserBusy: false, err: e.message || '启动浏览器登录失败' } } : f));
    }
  }

  async function cancelRaccoonBrowser() {
    try { await api('/api/login/raccoon_browser_cancel', {}); } catch (e) { /* 忽略 */ }
    if (raccoonBrowserPoll.current) { clearInterval(raccoonBrowserPoll.current); raccoonBrowserPoll.current = null; }
    setFlow((f) => (f.raccoon ? { ...f, raccoon: { ...f.raccoon, browser: null, browserBusy: false } } : f));
  }

  const raccoonView = flow.raccoon ? {
    ...flow.raccoon,
    setCallback: (v) => setFlow((f) => (f.raccoon ? { ...f, raccoon: { ...f.raccoon, callback: v } } : f)),
    newLink: newRaccoonLink,
    submitCallback: () => submitRaccoonCallback(flow.raccoon.callback),
    startBrowser: startRaccoonBrowser,
    cancelBrowser: cancelRaccoonBrowser,
  } : null;

  // 新手任务（首次电脑端/手机端登录奖励，各 3000 分）：只读本地台账 + 领取。
  function openRaccoonOnboarding(uid) {
    setFlow((f) => ({ ...f, raccoonOnboarding: { uid, status: null, err: '', busy: '', loading: true } }));
    (async () => {
      try {
        const st = await api(`/api/raccoon/onboarding?uid=${encodeURIComponent(uid)}`);
        setFlow((f) => (f.raccoonOnboarding ? { ...f, raccoonOnboarding: { ...f.raccoonOnboarding, status: st, loading: false } } : f));
      } catch (e) {
        setFlow((f) => (f.raccoonOnboarding ? { ...f, raccoonOnboarding: { ...f.raccoonOnboarding, loading: false, err: e.message || '读取失败' } } : f));
      }
    })();
  }

  function closeRaccoonOnboarding() {
    setFlow((f) => ({ ...f, raccoonOnboarding: null }));
  }

  async function claimRaccoonOnboarding(uid, taskKey) {
    setFlow((f) => (f.raccoonOnboarding ? { ...f, raccoonOnboarding: { ...f.raccoonOnboarding, busy: taskKey, err: '' } } : f));
    try {
      const r = await api('/api/raccoon/onboarding_claim', { uid, task_key: taskKey });
      toast(r && r.granted ? `已领取 ${r.points} 分` : '该奖励早已领取（幂等）');
      // 刷新任务状态
      try {
        const st = await api(`/api/raccoon/onboarding?uid=${encodeURIComponent(uid)}`);
        setFlow((f) => (f.raccoonOnboarding ? { ...f, raccoonOnboarding: { ...f.raccoonOnboarding, status: st, busy: '' } } : f));
      } catch (e) {
        setFlow((f) => (f.raccoonOnboarding ? { ...f, raccoonOnboarding: { ...f.raccoonOnboarding, busy: '' } } : f));
      }
      await loadState();
      refreshFees();
    } catch (e) {
      setFlow((f) => (f.raccoonOnboarding ? { ...f, raccoonOnboarding: { ...f.raccoonOnboarding, busy: '', err: e.message || '领取失败' } } : f));
    }
  }

  const raccoonOnboardingView = flow.raccoonOnboarding ? {
    ...flow.raccoonOnboarding,
    close: closeRaccoonOnboarding,
    claim: claimRaccoonOnboarding,
  } : null;

  // 账号卡片「⟳ 重登」的路由：各渠道补号形态不同，统一在这里分流。
  // 不走通用确认弹层的两个渠道（豆包扫码 / 灵犀双路径）必须单独路由，
  // 否则会弹出一个只能「登录」、没有扫码/粘贴入口的通用确认框。
  function relogin(g) {
    if (g === 'glm') { startGLMLogin(); return; }
    if (g === 'doubao') { openDoubaoDialog(); return; }
    if (g === 'lingxi') { promptLingxi(); return; }
    if (g === 'raccoon') { promptRaccoon(); return; }
    startLogin(g);
  }

  useEffect(() => () => {
    stopLoginPoll();
    stopGLMPoll();
    clearTimeout(glmTimer.current);
    stopDoubaoPoll();
    clearDoubaoTimer();
    if (raccoonBrowserPoll.current) { clearInterval(raccoonBrowserPoll.current); raccoonBrowserPoll.current = null; }
  }, []);

  const glmView = flow.glm ? {
    ...flow.glm,
    toggleManual: () => setFlow((f) => ({ ...f, glm: { ...f.glm, manualOpen: !f.glm.manualOpen } })),
    setToken: (v) => setFlow((f) => ({ ...f, glm: { ...f.glm, token: v } })),
    submit: () => submitGLMToken(flow.glm.token),
    cancel: cancelGLMLogin,
  } : null;

  const clineView = flow.cline ? {
    ...flow.cline,
    setKey: (v) => setFlow((f) => (f.cline ? { ...f, cline: { ...f.cline, key: v } } : f)),
    submit: () => submitClineKey(flow.cline.key),
    cancel: () => setFlow((f) => ({ ...f, cline: null })),
  } : null;

  // 顶栏渲染已收敛到 NavShell（登录态与非登录态共用）。

  const actions = useMemo(() => ({
    promptLogin, startGLMLogin, checkin, refreshOne, toggleDisable, removeAcct, startLogin, submitManual,
    setPendingManualURL: (v) => setFlow((f) => ({ ...f, pending: { ...f.pending, manualURL: v } })),
    checkinAll, refreshAll, refreshFees, openRename, copyUrl: (u) => copyText(u, '链接', toast),
    cancelLogin, confirmLogin: () => flow.confirm && startLogin(flow.confirm.channel),
    importLocal,
    closeConfirm: () => setFlow((f) => ({ ...f, confirm: null })),
    // 豆包 / 灵犀专用弹层的动作（卡片按钮与 ⟳ 重登都走这里）
    openDoubaoDialog, promptLingxi, submitDoubaoCookie, submitLingxiSID,
    restartDoubaoQr: () => startDoubaoQr(),
    cancelDoubao: () => closeDoubaoDialog(true),
    closeLingxi, relogin,
    promptRaccoon, closeRaccoon, openRaccoonOnboarding,
    busy,
  }), [state, flow.confirm, busy]);
  actionsRef.current = actions;

  // 未登录时必须仍然渲染整幅页面外壳，只在其上叠一层登录弹窗 —— 与 vanilla 一致。
  // vanilla 的面板 DOM 是静态 HTML，会话探针 showLogin(); return; 只是不填数据、不加载账号，
  // 顶栏与「纸」主题按钮始终在。若这里 early-return 成裸弹窗，用户在登录前就没有主题入口，
  // 而且整页外壳会闪失。
  if (!state) {
    return (
      <>
        <NavShell state={null} theme={theme} toggleTheme={toggleTheme}
                  onSettings={() => {}} onHelp={() => {}} onAbout={() => {}}
                  onCopy={() => {}} disabled />
        <div className="container">
          <section className="section" id="secAccounts" ref={sectionRef}>
            <div className="section-head">
              <div className="main-tabs">
                <button className="mtab active" id="mtabBtnAccounts">账号管理</button>
                <button className="mtab" id="mtabBtnUsage">用量与流水 <span className="ver" id="usageSince"></span></button>
                <button className="mtab" id="mtabBtnStats">运行统计</button>
              </div>
              <div className="panel-actions">
                <button className="btn" id="btnToggleFees" onClick={() => setShowFees(true)}>渠道费率</button>
              </div>
            </div>
            {/* 未登录也要把整幅操作区摆出来：vanilla 的面板 DOM 是静态的，
                会话探针只是不填数据。少了这些控件就是可见退化（实测 20 → 8 个）。 */}
            <div className="mtab-body" id="mtabAccounts">
              <Accounts state={null} actions={actions} knownUids={knownUids.current} active />
            </div>
            <div className="mtab-body hidden" id="mtabUsage" />
            <div className="mtab-body hidden" id="mtabStats" />
            <div className="footer">cy-work — 多渠道账号聚合 · 仅供个人学习 · 右键托盘图标退出</div>
          </section>
        </div>
        {showFees ? <Fees fees={fees} state={state} refreshBusy={busy.refreshFees} onRefresh={refreshFees}
            onCopy={(t, label) => copyText(t, label || '模型标识', toast)}
            onToast={toast}
            onClose={() => setShowFees(false)} /> : null}
        <AdminLogin open msg={loginMsg} onSubmit={(pass) => submitLogin(pass)} />
      </>
    );
  }

  return (
    <>
      <NavShell state={state} theme={theme} toggleTheme={toggleTheme}
                onSettings={() => setShowSettings(true)} onHelp={() => setShowHelp(true)} onAbout={() => setShowAbout(true)}
                onCopy={(txt, label) => { if (txt === null) { toast('当前未设置 API-Key'); return; } copyText(txt, label, toast); }} />

      <div className="container">
        <section className="section" id="secAccounts" ref={sectionRef}>
          <div className="section-head">
            <div className="main-tabs">
              <button className={`mtab${mainTab === 'accounts' ? ' active' : ''}`} id="mtabBtnAccounts"
                      onClick={() => setMainTab('accounts')}>账号管理</button>
              <button className={`mtab${mainTab === 'usage' ? ' active' : ''}`} id="mtabBtnUsage"
                      onClick={() => setMainTab('usage')}>
                用量与流水 <span className="ver" id="usageSince">{sinceText}</span>
              </button>
              <button className={`mtab${mainTab === 'stats' ? ' active' : ''}`} id="mtabBtnStats"
                      onClick={() => setMainTab('stats')}>运行统计</button>
            </div>
            <div className="panel-actions">
              <button className="btn" id="btnToggleFees" onClick={() => setShowFees(true)}>渠道费率</button>
            </div>
          </div>

          <div className={`mtab-body${mainTab === 'accounts' ? '' : ' hidden'}`} id="mtabAccounts">
            <Accounts state={state} actions={actions} knownUids={knownUids.current} active={mainTab === 'accounts'} />
          </div>
          <div className={`mtab-body${mainTab === 'usage' ? '' : ' hidden'}`} id="mtabUsage">
            <Usage active={mainTab === 'usage'} usageDays={usageDays} setUsageDays={pickUsageDays}
                   bump={usageNonce + (mainTab === 'usage' ? 1 : 0)} sinceSink={setSinceText} />
          </div>
          <div className={`mtab-body${mainTab === 'stats' ? '' : ' hidden'}`} id="mtabStats">
            {/* 里程碑 toast 走面板全局 toast（与顶栏复制提示同一通道），不单独弹窗 */}
            <Stats active={mainTab === 'stats'} onToast={toast} />
          </div>
        </section>

        <div className="footer">cy-work — 多渠道账号聚合 · 仅供个人学习 · 右键托盘图标退出</div>
      </div>

      {showFees ? <Fees fees={fees} state={state} refreshBusy={busy.refreshFees} onRefresh={refreshFees}
            onCopy={(t, label) => copyText(t, label || '模型标识', toast)}
            onToast={toast}
            onClose={() => setShowFees(false)} /> : null}
      {showSettings ? (
        <Settings key={JSON.stringify(state.compat) + state.listen_port}
                  state={state} onClose={() => setShowSettings(false)} onSaved={loadState}
                  onToast={toast} onEnsureSession={ensureSession} setAuthSession={setAuthSession}
                  onLogout={logout} onShowLogin={showLogin}
                  onSaveTimes={async (times) => {
                    try { await api('/api/config/checkin_times', { times }); toast('签到时间已更新'); loadState(); }
                    catch (e) { toast(e.message); }
                  }} />
      ) : null}
      <LoginFlow flow={{ ...flow, glm: glmView, cline: clineView, doubao: doubaoView, lingxi: lingxiView, raccoon: raccoonView, raccoonOnboarding: raccoonOnboardingView }} actions={{
        closeConfirm: () => setFlow((f) => ({ ...f, confirm: null })),
        confirmLogin: () => flow.confirm && startLogin(flow.confirm.channel),
        confirmImport: () => flow.confirm && importLocal(flow.confirm.channel),
        cancelLogin, copyUrl: (u) => copyText(u, '链接', toast),
        // 专用弹层的动作
        startLogin, submitDoubaoCookie, submitLingxiSID,
        restartDoubaoQr: () => startDoubaoQr(),
        cancelDoubao: () => closeDoubaoDialog(true),
        closeLingxi,
        closeRaccoonOnboarding,
        claimRaccoonOnboarding,
        importRaccoon: () => { setFlow((f) => ({ ...f, raccoon: null })); importLocal('raccoon'); },
      }} />
      <Confirm open={!!confirmBox} msg={confirmBox && confirmBox.msg}
               onOk={() => { const fn = confirmBox.onOk; setConfirmBox(null); fn(); }}
               onCancel={() => setConfirmBox(null)} />
      <Rename open={!!renameBox} uid={renameBox && shortUid(renameBox.uid)}
              current={renameBox ? { name: renameBox.name, isDefault: renameBox.isDefault } : null}
              onSave={saveRename} onCancel={() => setRenameBox(null)} />
      <Help open={showHelp} onClose={() => setShowHelp(false)} />
      <About open={showAbout} version={state.version} onClose={() => setShowAbout(false)} />
      <Toast text={toastText} />
    </>
  );
}

