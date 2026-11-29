import type { ConversationAttachmentDTO } from "@agents-desk/client/widget"
import {
  delegatesOpenLink,
  hasAppBridge,
  hasHostCapability,
  type HostMediaPayload,
  isAndroidWebView,
  openLink,
  resolveAbsoluteURL,
  saveMedia,
  shareMedia,
  viewNativeMedia,
} from "../host"

/** MediaGalleryItem 是全屏媒体查看器中统一承载图片与视频的条目。 */
export interface MediaGalleryItem {
  id: string
  kind: "image" | "video"
  url: string
  downloadUrl: string
  thumbUrl?: string
  filename: string
  contentType: string
  size: number
  width?: number
  height?: number
  durationMs?: number
}

/** MediaActionOutcome 描述一次保存、分享或复制动作的最终结果。 */
export type MediaActionOutcome = "saved" | "shared" | "copied" | "hint_long_press" | "cancelled" | "failed"

/** MediaCapabilities 描述当前宿主环境对媒体保存与分享的真实能力。 */
export interface MediaCapabilities {
  nativeSave: boolean
  nativeShare: boolean
  nativeViewer: boolean
  webShare: boolean
  restrictedWebView: boolean
}

/** toMediaGalleryItem 将可预览的图片或视频附件转换为全屏查看器条目。 */
export function toMediaGalleryItem(att: ConversationAttachmentDTO): MediaGalleryItem | null {
  if (att.kind !== "image" && att.kind !== "video") return null
  const url = att.url || (att.kind === "image" ? att.thumb_url : undefined)
  if (!url) return null
  return {
    id: att.id,
    kind: att.kind,
    url,
    downloadUrl: att.download_url || url,
    thumbUrl: att.thumb_url || (att.kind === "image" ? url : undefined),
    filename: att.filename || (att.kind === "video" ? "video.mp4" : "image.jpg"),
    contentType: att.content_type || (att.kind === "video" ? "video/mp4" : "image/jpeg"),
    size: att.size ?? 0,
    width: att.width || undefined,
    height: att.height || undefined,
    durationMs: att.duration_ms || undefined,
  }
}

/** collectMediaGallery 按消息顺序聚合会话或工单中的全部图片与视频，并按附件 ID 去重。 */
export function collectMediaGallery(groups: Array<ConversationAttachmentDTO[] | undefined>): MediaGalleryItem[] {
  const out: MediaGalleryItem[] = []
  const seen = new Set<string>()
  for (const list of groups) {
    if (!list) continue
    for (const att of list) {
      if (seen.has(att.id)) continue
      const item = toMediaGalleryItem(att)
      if (!item) continue
      seen.add(item.id)
      out.push(item)
    }
  }
  return out
}

/** toHostMediaPayload 将媒体画廊条目或附件 DTO 转为发往宿主桥的标准化载荷。 */
export function toHostMediaPayload(item: MediaGalleryItem | ConversationAttachmentDTO): HostMediaPayload {
  if ("downloadUrl" in item) {
    return {
      id: item.id,
      kind: item.kind,
      url: item.url,
      download_url: item.downloadUrl,
      thumb_url: item.thumbUrl,
      filename: item.filename,
      mime: item.contentType,
      size: item.size,
      width: item.width,
      height: item.height,
      duration_ms: item.durationMs,
    }
  }
  const kind: HostMediaPayload["kind"] = item.kind === "image" || item.kind === "video" ? item.kind : "file"
  const url = item.url || item.thumb_url || ""
  return {
    id: item.id,
    kind,
    url,
    download_url: item.download_url || url,
    thumb_url: item.thumb_url,
    filename: item.filename || "file",
    mime: item.content_type,
    size: item.size,
    width: item.width || undefined,
    height: item.height || undefined,
    duration_ms: item.duration_ms || undefined,
  }
}

/** detectMediaCapabilities 探测当前运行时支持的媒体保存、分享与原生查看能力。 */
export function detectMediaCapabilities(): MediaCapabilities {
  const webShare = typeof navigator !== "undefined" && typeof navigator.share === "function"
  return {
    nativeSave: hasHostCapability("save_media"),
    nativeShare: hasHostCapability("share_media"),
    nativeViewer: hasHostCapability("native_media_viewer"),
    webShare,
    restrictedWebView: !hasAppBridge() && isAndroidWebView(),
  }
}

/** openMediaInNativeViewer 当宿主声明支持原生媒体画廊时，将整个画廊与当前下标转交给原生组件打开。 */
export function openMediaInNativeViewer(items: MediaGalleryItem[], index: number): boolean {
  if (!hasHostCapability("native_media_viewer")) return false
  return viewNativeMedia(items.map(toHostMediaPayload), index)
}

/** copyText 将文本写入剪贴板，并在不支持 Clipboard API 的 WebView 中降级为临时输入框复制。 */
export async function copyText(text: string): Promise<boolean> {
  if (!text) return false
  if (typeof navigator !== "undefined" && navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(text)
      return true
    } catch {
      // 无权限或非安全上下文时降级为 execCommand
    }
  }
  if (typeof document === "undefined" || !document.body) return false
  const ta = document.createElement("textarea")
  ta.value = text
  ta.setAttribute("readonly", "")
  ta.style.position = "fixed"
  ta.style.opacity = "0"
  ta.style.pointerEvents = "none"
  document.body.appendChild(ta)
  ta.select()
  ta.setSelectionRange(0, text.length)
  let ok = false
  try {
    ok = document.execCommand("copy")
  } catch {
    ok = false
  }
  document.body.removeChild(ta)
  return ok
}

/** copyMediaLink 复制媒体的绝对下载地址到剪贴板。 */
export async function copyMediaLink(item: HostMediaPayload): Promise<boolean> {
  const target = resolveAbsoluteURL(item.download_url || item.url)
  return copyText(target)
}

/** triggerAnchorDownload 通过同页隐藏锚点触发浏览器下载。 */
function triggerAnchorDownload(href: string, filename: string): void {
  if (typeof document === "undefined" || !document.body) return
  const a = document.createElement("a")
  a.href = href
  a.download = filename || "download"
  a.rel = "noopener"
  a.style.display = "none"
  document.body.appendChild(a)
  a.click()
  document.body.removeChild(a)
}

/** fetchAsFile 通过同源下载接口拉取媒体二进制并构造 File，用于 Web Share 或无跳转 Blob 下载。 */
async function fetchAsFile(url: string, filename: string, mime?: string): Promise<File | null> {
  if (typeof fetch !== "function" || typeof File === "undefined") return null
  try {
    const res = await fetch(url, { credentials: "same-origin" })
    if (!res.ok) return null
    const blob = await res.blob()
    const type = blob.type || mime || "application/octet-stream"
    return new File([blob], filename || "download", { type })
  } catch {
    return null
  }
}

/** isAbortError 判断异常是否为用户主动取消系统分享面板。 */
function isAbortError(err: unknown): boolean {
  return typeof err === "object" && err !== null && "name" in err && (err as { name?: string }).name === "AbortError"
}

/** MAX_BLOB_FETCH_BYTES 限制客户端内存拉取 Blob 的上限（30 MiB），超出时直接走浏览器同源下载流。 */
const MAX_BLOB_FETCH_BYTES = 30 * 1024 * 1024

/**
 * saveMediaFile 按宿主能力阶梯执行媒体或文件保存：
 *   1. 宿主声明 save_media → 交由原生下载入相册或下载目录；
 *   2. 移动端支持 Web Share 文件分享 → 拉取文件调起系统分享/保存面板；
 *   3. 标准浏览器 → 同源拉取 Blob 触发同页保存（超大容量直接触发同源下载流）；
 *   4. 受限 Android WebView → 图片引导长按保存，视频与文档复制绝对下载链接。
 */
export async function saveMediaFile(item: HostMediaPayload): Promise<MediaActionOutcome> {
  if (saveMedia(item)) return "saved"

  const downloadUrl = item.download_url || item.url
  if (!downloadUrl) return "failed"

  const caps = detectMediaCapabilities()
  const isTouchMobile =
    typeof window !== "undefined" &&
    typeof window.matchMedia === "function" &&
    window.matchMedia("(max-width: 768px), (pointer: coarse)").matches
  const canFetchInMemory = !item.size || item.size <= MAX_BLOB_FETCH_BYTES

  // 移动端在支持文件分享的环境中优先唤起系统分享/保存面板，解决移动端浏览器与部分 WebView 无法落盘的问题。
  let fetchedFile: File | null = null
  if (isTouchMobile && caps.webShare && canFetchInMemory && typeof navigator.canShare === "function") {
    fetchedFile = await fetchAsFile(downloadUrl, item.filename, item.mime)
    if (fetchedFile) {
      let shareable = false
      try {
        shareable = navigator.canShare({ files: [fetchedFile] })
      } catch {
        shareable = false
      }
      if (shareable) {
        try {
          await navigator.share({ files: [fetchedFile], title: item.filename })
          return "shared"
        } catch (err) {
          if (isAbortError(err)) return "cancelled"
        }
      }
    }
  }

  // 无原生桥且不支持文件分享的受限 Android WebView：图片提示长按保存，视频与文档复制链接避免假死按钮。
  if (caps.restrictedWebView) {
    if (item.kind === "image") return "hint_long_press"
    return (await copyMediaLink(item)) ? "copied" : "failed"
  }

  // 仅有旧版 open_url 桥接的 App（未声明 save_media）在下载非图片文档或视频时，将绝对下载地址交由宿主打开。
  if (hasAppBridge() && delegatesOpenLink()) {
    openLink(downloadUrl)
    return "saved"
  }

  // 标准浏览器：优先通过同源 Blob 触发同页下载并保留准确文件名。
  if (canFetchInMemory && typeof URL !== "undefined" && typeof URL.createObjectURL === "function") {
    const file = fetchedFile ?? (await fetchAsFile(downloadUrl, item.filename, item.mime))
    if (file) {
      const blobUrl = URL.createObjectURL(file)
      triggerAnchorDownload(blobUrl, item.filename)
      setTimeout(() => URL.revokeObjectURL(blobUrl), 60_000)
      return "saved"
    }
  }

  triggerAnchorDownload(downloadUrl, item.filename)
  return "saved"
}

/**
 * shareMediaFile 按宿主能力阶梯执行分享：
 *   1. 宿主声明 share_media → 拉起原生系统分享面板；
 *   2. 支持 Web Share API → 优先分享文件本体，不支持文件分享时分享绝对链接；
 *   3. 其他环境 → 复制绝对链接到剪贴板。
 */
export async function shareMediaFile(item: HostMediaPayload): Promise<MediaActionOutcome> {
  if (shareMedia(item)) return "shared"

  const downloadUrl = item.download_url || item.url
  const absUrl = resolveAbsoluteURL(downloadUrl || item.url)
  if (!absUrl) return "failed"

  if (typeof navigator !== "undefined" && typeof navigator.share === "function") {
    const canFetchInMemory = !item.size || item.size <= MAX_BLOB_FETCH_BYTES
    if (canFetchInMemory && typeof navigator.canShare === "function") {
      const file = await fetchAsFile(downloadUrl, item.filename, item.mime)
      if (file) {
        let shareable = false
        try {
          shareable = navigator.canShare({ files: [file] })
        } catch {
          shareable = false
        }
        if (shareable) {
          try {
            await navigator.share({ files: [file], title: item.filename })
            return "shared"
          } catch (err) {
            if (isAbortError(err)) return "cancelled"
          }
        }
      }
    }
    try {
      await navigator.share({ title: item.filename, url: absUrl })
      return "shared"
    } catch (err) {
      if (isAbortError(err)) return "cancelled"
    }
  }

  return (await copyText(absUrl)) ? "copied" : "failed"
}
