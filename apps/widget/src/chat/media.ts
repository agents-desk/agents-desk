import type { ConversationAttachmentDTO } from "@agents-desk/client/widget"

/** MediaGalleryItem 是全屏媒体查看器中统一承载图片与视频的条目。 */
export interface MediaGalleryItem {
  id: string
  kind: "image" | "video"
  url: string
  thumbUrl?: string
  filename: string
  durationMs?: number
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
    thumbUrl: att.thumb_url || (att.kind === "image" ? url : undefined),
    filename: att.filename || (att.kind === "video" ? "video.mp4" : "image.jpg"),
    durationMs: att.duration_ms || undefined,
  }
}

/** collectMessageMedia 按消息气泡展示顺序（图片在前、视频在后）收集单条消息中的可预览媒体，并按附件 ID 去重。 */
export function collectMessageMedia(attachments?: ConversationAttachmentDTO[]): MediaGalleryItem[] {
  if (!attachments || attachments.length === 0) return []
  const out: MediaGalleryItem[] = []
  const seen = new Set<string>()
  const ordered = [
    ...attachments.filter((a) => a.kind === "image"),
    ...attachments.filter((a) => a.kind === "video"),
  ]
  for (const att of ordered) {
    if (seen.has(att.id)) continue
    const item = toMediaGalleryItem(att)
    if (!item) continue
    seen.add(item.id)
    out.push(item)
  }
  return out
}
