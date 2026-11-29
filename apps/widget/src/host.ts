// 聊天窗口和外面的通信。聊天窗口有三种运行方式：
//   - 浮窗嵌入：产品网站的 loader.js 把它放在右下角 iframe 中（embed=1），通过 postMessage 和 loader.js 通信；
//   - 容器内联：H5 或单页应用在自己的页面容器中放 iframe（embed=1&inline=1），通过 postMessage 通信，默认直接展开铺满容器；
//   - 独立：App 用 WebView 整页打开，或者直接在浏览器中打开。App 在页面加载前设置 window.agentsDesk = { user_token, lang, capabilities }，
//     之后调用 window.AgentsDesk(命令) 切换身份或语言；聊天窗口通过 App 提供的桥通知 App。
// 发给外面的消息包含窗口开合、全屏逃逸、标题元数据、未读数、令牌刷新、外链与结构化媒体动作，不带会话正文。

/** PREFIX 是聊天窗口和父页面之间每条消息的类型前缀。 */
const PREFIX = "agents-desk:"

/** search 是聊天窗口页面的查询参数：channel 是聊天插件，lang 是显式语言，embed=1 表示在 iframe 中，inline=1 表示内联铺满容器，hide_close=1 表示宿主自己有关闭按钮。 */
const search = new URLSearchParams(typeof location === "undefined" ? "" : location.search)

/** channel 是这个聊天窗口的聊天插件 ID。 */
export const channel = search.get("channel") ?? ""

/** embedded 报告聊天窗口是不是被父页面放在 iframe 中（带 embed=1）。 */
export const embedded = search.get("embed") === "1" && typeof window !== "undefined" && window.parent !== window

/** inline 报告聊天窗口是不是内联铺满父页面容器（embed=1&inline=1）：不渲染右下角启动按钮，默认直接展开。 */
export const inline = embedded && search.get("inline") === "1"

// 浮窗嵌入时页面背景透明（widget.css）；容器内联与独立模式使用实底背景
if (embedded && !inline) document.documentElement.dataset.embedded = ""

/** HostCapability 是宿主（父页面或 App 原生壳）声明支持的扩展能力。 */
export type HostCapability = "open_url" | "save_media" | "share_media" | "native_media_viewer"

/** HostMediaPayload 是发往宿主桥的单个媒体或文件描述，所有 URL 均为绝对地址。 */
export interface HostMediaPayload {
  id?: string
  kind: "image" | "video" | "file"
  url: string
  download_url?: string
  thumb_url?: string
  filename: string
  mime?: string
  size?: number
  width?: number
  height?: number
  duration_ms?: number
}

/** hostCapabilities 保存嵌入模式握手或 App 启动配置中宿主声明的能力集合。 */
const hostCapabilities = new Set<HostCapability>()

/** parentOrigin 在 init 握手后锁定父页面源，用于校验后续 postMessage 来源并定向发送消息。 */
let parentOrigin: string | undefined

/** fullscreenListeners 订阅浮窗全屏逃逸状态，便于桌面浮窗保持聊天面板在右下角不动。 */
const fullscreenListeners = new Set<(active: boolean) => void>()

/** fullscreenActive 记录当前是否处于宿主全屏逃逸模式。 */
let fullscreenActive = false

/** Command 是外面发给聊天窗口的命令。 */
export type Command =
  | { command: "open" }
  | { command: "close" }
  | { command: "login"; user_token: string }
  | { command: "logout" }
  | { command: "setLanguage"; lang: string }

/** Bridge 是 App 在 WebView 中提供的桥：iOS 的 messageHandlers.agentsDesk，Android 和 Flutter 的 AgentsDeskBridge，React Native 的 ReactNativeWebView。 */
interface Bridge {
  postMessage(message: string | object): void
}

declare global {
  interface Window {
    agentsDesk?: {
      channel?: string
      user_token?: string
      lang?: string
      capabilities?: string[]
    }
    AgentsDesk?: (command: string, arg?: { user_token?: string; lang?: string }) => void
    AgentsDeskBridge?: Bridge
    ReactNativeWebView?: Bridge
    webkit?: { messageHandlers?: { agentsDesk?: Bridge } }
  }
}

/** isHostCapability 校验字符串是否为受支持的宿主能力标识。 */
function isHostCapability(v: unknown): v is HostCapability {
  return v === "open_url" || v === "save_media" || v === "share_media" || v === "native_media_viewer"
}

/** registerCapabilities 解析并合并宿主声明的能力列表。 */
function registerCapabilities(raw: unknown): void {
  if (!Array.isArray(raw)) return
  for (const item of raw) {
    if (isHostCapability(item)) hostCapabilities.add(item)
  }
}

/** appBridge 返回 App 提供的桥；直接在浏览器中打开时没有。 */
function appBridge(): ((message: object) => void) | undefined {
  if (typeof window === "undefined") return undefined
  const ios = window.webkit?.messageHandlers?.agentsDesk
  if (ios) return (m) => ios.postMessage(m)
  const android = window.AgentsDeskBridge
  if (android) return (m) => android.postMessage(JSON.stringify(m))
  const rn = window.ReactNativeWebView
  if (rn) return (m) => rn.postMessage(JSON.stringify(m))
  return undefined
}

/** hasAppBridge 报告当前页面是否运行在注入了原生桥的 App WebView 中。 */
export function hasAppBridge(): boolean {
  return appBridge() !== undefined
}

/** resolveAbsoluteURL 将站内相对路径规范化为包含协议与域名的绝对地址，避免宿主与原生 Intent 解析失败。 */
export function resolveAbsoluteURL(raw: string): string {
  if (!raw) return raw
  if (/^[a-zA-Z][a-zA-Z\d+\-.]*:/.test(raw)) return raw
  const base =
    typeof location !== "undefined"
      ? location.href && /^https?:\/\//i.test(location.href)
        ? location.href
        : location.origin && location.origin !== "null"
          ? location.origin
          : undefined
      : undefined
  if (!base) return raw
  try {
    return new URL(raw, base).href
  } catch {
    return raw
  }
}

/** normalizeMediaPayload 将媒体消息中的地址统一转为绝对地址。 */
function normalizeMediaPayload(item: HostMediaPayload): HostMediaPayload {
  return {
    ...item,
    url: resolveAbsoluteURL(item.url),
    download_url: item.download_url ? resolveAbsoluteURL(item.download_url) : undefined,
    thumb_url: item.thumb_url ? resolveAbsoluteURL(item.thumb_url) : undefined,
  }
}

/** isAndroidWebView 判断当前是否运行在 Android WebView（含常见内置浏览器容器）中。 */
export function isAndroidWebView(): boolean {
  if (typeof navigator === "undefined" || typeof navigator.userAgent !== "string") return false
  const ua = navigator.userAgent
  if (!/\bAndroid\b/i.test(ua)) return false
  return /;\s*wv\)/i.test(ua) || /\bwv\b/i.test(ua) || (/Version\/\d+\.\d+/i.test(ua) && /Chrome\/\d+/i.test(ua))
}

/** hasHostCapability 报告宿主是否具备指定能力；独立模式带 App 桥时默认具备 open_url。 */
export function hasHostCapability(cap: HostCapability): boolean {
  if (!embedded) {
    if (!appBridge()) return false
    if (cap === "open_url") return true
    if (hostCapabilities.has(cap)) return true
    const declared = window.agentsDesk?.capabilities
    return Array.isArray(declared) && declared.includes(cap)
  }
  return hostCapabilities.has(cap)
}

/** hasCloseButton 报告聊天窗口要不要显示关闭按钮：浮窗嵌入时总是显示（收起）；容器内联或独立带 App 桥时，宿主未要求隐藏（hide_close=1）则显示。 */
export function hasCloseButton(): boolean {
  if (embedded && !inline) return true
  if (inline) return search.get("hide_close") !== "1"
  return appBridge() !== undefined && search.get("hide_close") !== "1"
}

/** delegatesOpenLink 报告外链是否交由宿主打开：独立模式有 App 桥，或嵌入模式的父页面声明了 open_url。 */
export function delegatesOpenLink(): boolean {
  return hasHostCapability("open_url")
}

/** tell 把消息发给外面：嵌入时发给父页面，独立时发给 App 的桥；直接在浏览器中打开时什么也不做。 */
export function tell(
  type: "ready" | "open" | "close" | "fullscreen" | "unread" | "open_url" | "save_media" | "share_media" | "view_media" | "need_token" | "meta",
  data: Record<string, unknown> = {},
): void {
  if (embedded) {
    window.parent.postMessage({ type: PREFIX + type, ...data }, parentOrigin ?? "*")
    return
  }
  appBridge()?.({ type, ...data })
}

/** setFullscreen 通知宿主切换全屏逃逸模式（用于桌面嵌入浮窗打开全屏媒体查看器时铺满浏览器视口）。 */
export function setFullscreen(active: boolean): void {
  if (fullscreenActive === active) return
  fullscreenActive = active
  if (embedded && !inline) {
    tell("fullscreen", { active })
  }
  for (const fn of fullscreenListeners) fn(active)
}

/** subscribeFullscreen 订阅浮窗全屏逃逸状态变化，返回取消订阅函数。 */
export function subscribeFullscreen(fn: (active: boolean) => void): () => void {
  fullscreenListeners.add(fn)
  return () => {
    fullscreenListeners.delete(fn)
  }
}

/** isFullscreenActive 返回当前是否处于宿主全屏逃逸状态。 */
export function isFullscreenActive(): boolean {
  return fullscreenActive
}

/** openLink 打开消息中的链接：宿主接管时发出绝对地址的 open_url，其他时候在新的标签页中打开。 */
export function openLink(url: string): void {
  const abs = resolveAbsoluteURL(url)
  if (delegatesOpenLink()) {
    tell("open_url", { url: abs })
    return
  }
  window.open(abs, "_blank", "noopener")
}

/** saveMedia 请求宿主通过原生能力将媒体或文件保存到系统相册或下载目录。 */
export function saveMedia(item: HostMediaPayload): boolean {
  if (!hasHostCapability("save_media")) return false
  const normalized = normalizeMediaPayload(item)
  tell("save_media", {
    url: normalized.download_url || normalized.url,
    preview_url: normalized.url,
    filename: normalized.filename,
    mime: normalized.mime,
    kind: normalized.kind,
    size: normalized.size,
  })
  return true
}

/** shareMedia 请求宿主拉起原生系统分享面板分享指定媒体或文件。 */
export function shareMedia(item: HostMediaPayload): boolean {
  if (!hasHostCapability("share_media")) return false
  const normalized = normalizeMediaPayload(item)
  tell("share_media", {
    url: normalized.download_url || normalized.url,
    preview_url: normalized.url,
    filename: normalized.filename,
    mime: normalized.mime,
    kind: normalized.kind,
    size: normalized.size,
  })
  return true
}

/** viewNativeMedia 请求宿主使用原生媒体画廊/播放器预览媒体列表。 */
export function viewNativeMedia(items: HostMediaPayload[], index: number): boolean {
  if (!hasHostCapability("native_media_viewer") || items.length === 0) return false
  const clamped = Math.max(0, Math.min(index, items.length - 1))
  tell("view_media", {
    items: items.map(normalizeMediaPayload),
    index: clamped,
  })
  return true
}

/** Init 是 loader.js 在聊天窗口准备好后发来的初始状态。 */
export interface Init {
  userToken?: string // 已登录用户的身份
  lang?: string // 宿主显式指定的语言（window.agentsDesk.lang）
  hostLang?: string // 宿主页面的 <html lang>
  mobile: boolean // 产品页面是不是手机的宽度，展开后占满屏幕
  referrer?: string // 嵌入聊天窗口的产品页面地址
}

/**
 * listen 接收外面发来的命令和布局：嵌入时只接受 window.parent 发来、带前缀的消息；独立时由 App 调用 window.AgentsDesk。
 * 返回取消监听的函数。
 */
export function listen(handlers: { command: (c: Command) => void; layout: (mobile: boolean) => void }): () => void {
  if (embedded) {
    const onMessage = (e: MessageEvent) => {
      if (e.source !== window.parent || typeof e.data?.type !== "string" || !e.data.type.startsWith(PREFIX)) return
      if (parentOrigin && e.origin !== parentOrigin) return
      const type = e.data.type.slice(PREFIX.length)
      if (type === "layout") handlers.layout(Boolean(e.data.mobile))
      if (type === "command") handlers.command(e.data as Command)
    }
    window.addEventListener("message", onMessage)
    return () => window.removeEventListener("message", onMessage)
  }
  window.AgentsDesk = (command, arg) => {
    if (command === "login" && arg?.user_token) handlers.command({ command: "login", user_token: arg.user_token })
    if (command === "setLanguage" && arg?.lang) handlers.command({ command: "setLanguage", lang: arg.lang })
    if (command === "logout" || command === "open" || command === "close") handlers.command({ command })
  }
  return () => {
    window.AgentsDesk = undefined
  }
}

/**
 * waitInit 等待外面给出的初始状态：嵌入时等父页面的 init（最多一秒半，父页面未应答时按访客继续，内联模式固定铺满容器）；
 * 独立时读取 App 在页面加载前设置的 window.agentsDesk，总是占满屏幕。
 */
export function waitInit(): Promise<Init> {
  if (!embedded) {
    registerCapabilities(window.agentsDesk?.capabilities)
    const referrer = typeof document !== "undefined" && document.referrer ? document.referrer : undefined
    return Promise.resolve({
      userToken: window.agentsDesk?.user_token,
      lang: window.agentsDesk?.lang,
      mobile: true,
      referrer,
    })
  }
  return new Promise((resolve) => {
    const timer = setTimeout(() => done({ mobile: inline }), 1500)
    const onMessage = (e: MessageEvent) => {
      if (e.source !== window.parent || e.data?.type !== PREFIX + "init") return
      if (e.origin && e.origin !== "null") parentOrigin = e.origin
      if (e.data.open_url) hostCapabilities.add("open_url")
      registerCapabilities(e.data.capabilities)
      done({
        userToken: e.data.user_token || undefined,
        lang: typeof e.data.lang === "string" && e.data.lang ? e.data.lang : undefined,
        hostLang: typeof e.data.host_lang === "string" && e.data.host_lang ? e.data.host_lang : undefined,
        mobile: inline || Boolean(e.data.mobile),
        referrer: typeof e.data.referrer === "string" && e.data.referrer ? e.data.referrer : undefined,
      })
    }
    const done = (init: Init) => {
      clearTimeout(timer)
      window.removeEventListener("message", onMessage)
      resolve(init)
    }
    window.addEventListener("message", onMessage)
    tell("ready")
  })
}
