import type { FileAttachmentLimits } from "@agents-desk/client/api"
import type {
  ConversationAttachmentDTO,
  ConversationAttachmentInput,
  ConversationPreviewAttachment,
  File as UploadedFile,
} from "@agents-desk/client/tenant"
import { ActionIcon, Box, Group, Loader, Progress, Stack, Text, Tooltip, UnstyledButton } from "@mantine/core"
import {
  IconAlertCircle,
  IconDownload,
  IconFile,
  IconFileSpreadsheet,
  IconFileText,
  IconFileZip,
  IconMicrophone,
  IconMovie,
  IconMusic,
  IconPlayerPlay,
  IconRefresh,
  IconX,
} from "@tabler/icons-react"
import { useQuery, useQueryClient } from "@tanstack/react-query"
import { uploadFile } from "@go-tenon/client"
import { formatFileSize, notifyError, type UploadQueueItem, useT } from "@go-tenon/ui"
import { type ReactNode, useCallback, useEffect, useState } from "react"
import { apiKit, kit, tenantApi } from "../api"
import { type AttachmentFetchProgress, clearAttachmentProgress, useAttachmentProgress } from "./channel"

/** ATTACHMENT_ACCEPT 为 undefined，允许工作区成员选择和拖入任意类型的文件附件。 */
export const ATTACHMENT_ACCEPT: string | undefined = undefined

const INLINE_IMAGE_TYPES = new Set(["image/png", "image/jpeg", "image/webp", "image/gif"])

const FALLBACK_ATTACHMENT_LIMITS: FileAttachmentLimits = {
  max_attachments: 10,
  max_image_bytes: 10 * 1024 * 1024,
  max_audio_bytes: 15 * 1024 * 1024,
  max_file_bytes: 20 * 1024 * 1024,
  max_video_bytes: 50 * 1024 * 1024,
}

/** attachmentMaxSizeFor 根据平台附件限制返回单个文件允许的最大字节数。 */
export function attachmentMaxSizeFor(limits: FileAttachmentLimits, file: File): number {
  if (INLINE_IMAGE_TYPES.has(file.type.toLowerCase())) return limits.max_image_bytes
  if (file.type.startsWith("video/") || /\.(mp4|mov|webm)$/i.test(file.name)) return limits.max_video_bytes
  if (file.type.startsWith("audio/") || /\.(ogg|oga|opus|mp3|m4a|wav|aac|flac)$/i.test(file.name)) return limits.max_audio_bytes
  return limits.max_file_bytes
}

/** useAttachmentLimits 读取平台管理后台配置的工作区生效附件限制，供各输入框的上传队列实时使用。 */
export function useAttachmentLimits(): { maxFiles: number; maxSize: (file: File) => number } {
  const site = useQuery(apiKit.queries.site.get())
  const limits = site.data?.attachments ?? FALLBACK_ATTACHMENT_LIMITS
  const maxSize = useCallback((file: File) => attachmentMaxSizeFor(limits, file), [limits])
  return { maxFiles: limits.max_attachments, maxSize }
}

/** UploadedMedia 是前端上传完一个媒体附件后的结果（含可选音频时长）。 */
export interface UploadedMedia {
  file: UploadedFile
  durationMs?: number
}

/** toAttachmentInput 将已上传的媒体结果转换为发消息接口要求的 ConversationAttachmentInput。 */
export function toAttachmentInput(m: UploadedMedia): ConversationAttachmentInput {
  return {
    file_id: m.file.id,
    duration_ms: m.durationMs,
  }
}

/**
 * uploadMediaFile 上传一个媒体文件（优先 S3 直传与并发分片，本地磁盘透明降级）：
 * 音频提取时长，视频封面与元数据由服务端 ffmpeg 后台任务统一生成，并透传取消信号与上传进度。
 */
export async function uploadMediaFile(
  file: File,
  options?: { signal?: AbortSignal; onProgress?: (progress: number) => void },
): Promise<UploadedMedia> {
  const send = () =>
    uploadFile(file, tenantApi.file, {
      signal: options?.signal,
      onProgress: options?.onProgress
        ? ({ loaded, total }) => options.onProgress?.(total > 0 ? loaded / total : 1)
        : undefined,
    })
  const isAudio = file.type.startsWith("audio/") || /\.(ogg|oga|opus|mp3|m4a|wav|aac|flac)$/i.test(file.name)
  if (isAudio) {
    const [uploaded, durationMs] = await Promise.all([send(), probeAudioDuration(file)])
    return { file: uploaded, durationMs }
  }
  return { file: await send() }
}

/** probeAudioDuration 使用浏览器原生 audio 读取音频时长（毫秒）。 */
function probeAudioDuration(file: File): Promise<number | undefined> {
  return new Promise((resolve) => {
    const url = URL.createObjectURL(file)
    const audio = document.createElement("audio")
    audio.preload = "metadata"
    let done = false
    const finish = (ms?: number) => {
      if (done) return
      done = true
      clearTimeout(timer)
      audio.removeAttribute("src")
      audio.load()
      URL.revokeObjectURL(url)
      resolve(ms)
    }
    const timer = window.setTimeout(() => finish(undefined), 3000)
    audio.onloadedmetadata = () => {
      const ms = Number.isFinite(audio.duration) && audio.duration > 0 ? Math.round(audio.duration * 1000) : undefined
      finish(ms)
    }
    audio.onerror = () => finish(undefined)
    audio.src = url
  })
}

/** formatDuration 将毫秒格式化为 m:ss（超过 1 小时为 h:mm:ss）。 */
export function formatDuration(ms?: number): string {
  if (!ms || ms <= 0) return ""
  const totalSec = Math.max(1, Math.round(ms / 1000))
  const h = Math.floor(totalSec / 3600)
  const m = Math.floor((totalSec % 3600) / 60)
  const s = totalSec % 60
  if (h > 0) return `${h}:${String(m).padStart(2, "0")}:${String(s).padStart(2, "0")}`
  return `${m}:${String(s).padStart(2, "0")}`
}

/** LightboxImage 是灯箱正在预览的原图信息。 */
export interface LightboxImage {
  src: string
  filename?: string
}

/**
 * previewSummary 拼出会话列表和历史记录里的最后一条消息摘要：有附件时按界面语言显示“[图片]”、“[视频]”、“[语音]”或“[文件]”，
 * 同时带文字时把摘要放在文字前面。
 */
export function previewSummary(
  preview: string,
  attachment: ConversationPreviewAttachment | undefined,
  t: ReturnType<typeof useT>,
): string {
  if (!attachment) return preview
  const label =
    attachment.kind === "image"
      ? t("inbox.preview_image")
      : attachment.kind === "video"
        ? t("inbox.preview_video")
        : attachment.kind === "audio"
          ? t("inbox.preview_audio")
          : t("inbox.preview_file")
  if (!preview.trim()) return attachment.count > 1 ? `${label} ×${attachment.count}` : label
  return `${label} ${preview}`
}

/** fileIcon 按文件类型和扩展名返回合适的文档或媒体图标。 */
function fileIcon(contentType: string, filename: string, size = 18): ReactNode {
  const ct = contentType.toLowerCase()
  const name = filename.toLowerCase()
  if (ct.startsWith("video/") || /\.(mp4|mov|webm)$/.test(name)) return <IconMovie size={size} stroke={1.6} />
  if (ct.startsWith("audio/") || /\.(ogg|oga|opus|mp3|m4a|wav|aac|flac)$/.test(name)) return <IconMusic size={size} stroke={1.6} />
  if (ct.includes("zip") || name.endsWith(".zip")) return <IconFileZip size={size} stroke={1.6} />
  if (ct.includes("spreadsheet") || ct.includes("excel") || ct === "text/csv" || /\.(xlsx?|csv)$/.test(name)) {
    return <IconFileSpreadsheet size={size} stroke={1.6} />
  }
  if (ct.includes("pdf") || ct.includes("word") || ct.startsWith("text/") || ct === "application/json" || /\.(pdf|docx?|txt|md|log|json)$/.test(name)) {
    return <IconFileText size={size} stroke={1.6} />
  }
  return <IconFile size={size} stroke={1.6} />
}

/**
 * AttachmentStrip 是回复框上方的待发送附件队列条：图片显示缩略图，视频/音频/文件显示名称、体积与封面，
 * 上传中显示进度指示，失败时可重试，每项都可以移除。
 */
export function AttachmentStrip({
  items,
  onRemove,
  onRetry,
}: {
  items: UploadQueueItem<UploadedMedia>[]
  onRemove: (id: string) => void
  onRetry: (id: string) => void
}): ReactNode {
  const t = useT()
  if (items.length === 0) return null
  return (
    <Group gap={8} mb={8} wrap="wrap" className="inbox-attach-strip">
      {items.map((it) => {
        const thumbSrc = it.preview
        const dur = formatDuration(it.result?.durationMs)
        const isVideo = it.file.type.startsWith("video/") || /\.(mp4|mov|webm)$/i.test(it.file.name)
        return thumbSrc ? (
          <Box key={it.id} className="inbox-attach-thumb" data-error={it.status === "error" || undefined}>
            <img src={thumbSrc} alt={it.file.name} />
            {isVideo && it.status === "ready" && (
              <Box className="inbox-attach-badge">
                <IconPlayerPlay size={10} />
                {dur && <span>{dur}</span>}
              </Box>
            )}
            {it.status === "uploading" && (
              <Box className="inbox-attach-overlay" aria-label={t("inbox.attach_uploading")}>
                <Loader size={16} color="white" />
              </Box>
            )}
            {it.status === "error" && (
              <Tooltip label={it.error || t("inbox.attach_retry")} multiline maw={240}>
                <UnstyledButton
                  className="inbox-attach-overlay inbox-attach-overlay-error"
                  onClick={() => onRetry(it.id)}
                  aria-label={t("inbox.attach_retry")}
                >
                  <IconRefresh size={16} />
                </UnstyledButton>
              </Tooltip>
            )}
            <ActionIcon
              size={18}
              radius="xl"
              variant="filled"
              color="dark"
              className="inbox-attach-remove"
              onClick={() => onRemove(it.id)}
              aria-label={t("inbox.attach_remove")}
            >
              <IconX size={12} />
            </ActionIcon>
          </Box>
        ) : (
          <Group key={it.id} gap={6} wrap="nowrap" px={8} py={5} className="inbox-attach-file" data-error={it.status === "error" || undefined}>
            <Box className="inbox-attach-file-icon" c={it.status === "error" ? "red" : "dimmed"}>
              {it.status === "uploading" ? (
                <Loader size={14} />
              ) : it.status === "error" ? (
                <IconAlertCircle size={16} />
              ) : (
                fileIcon(it.file.type, it.file.name, 16)
              )}
            </Box>
            <Box style={{ minWidth: 0, flex: 1 }}>
              <Tooltip label={it.status === "error" ? (it.error ?? it.file.name) : it.file.name} openDelay={300}>
                <Text size="xs" fw={500} truncate>
                  {it.file.name}
                </Text>
              </Tooltip>
              <Text size="xs" c={it.status === "error" ? "red" : "dimmed"} truncate>
                {it.status === "error"
                  ? (it.error ?? formatFileSize(it.file.size))
                  : it.status === "uploading" && it.progress !== undefined && it.progress > 0 && it.progress < 1
                    ? `${Math.round(it.progress * 100)}% · ${formatFileSize(it.file.size)}`
                    : [dur, formatFileSize(it.file.size)].filter(Boolean).join(" · ")}
              </Text>
            </Box>
            {it.status === "error" && (
              <Tooltip label={t("inbox.attach_retry")}>
                <ActionIcon size="xs" variant="subtle" color="red" onClick={() => onRetry(it.id)} aria-label={t("inbox.attach_retry")}>
                  <IconRefresh size={14} />
                </ActionIcon>
              </Tooltip>
            )}
            <ActionIcon size="xs" variant="subtle" color="gray" onClick={() => onRemove(it.id)} aria-label={t("inbox.attach_remove")}>
              <IconX size={14} />
            </ActionIcon>
          </Group>
        )
      })}
    </Group>
  )
}

/** isPermanentAttachmentError 报告附件是否因不可重试的永久错误（超限、格式不支持、源文件失效）而不可拉取。 */
function isPermanentAttachmentError(att: ConversationAttachmentDTO): boolean {
  if (att.status !== "unavailable") return false
  return (
    att.error === "channel.media_too_large" ||
    att.error === "filesystem.not_accepted" ||
    att.error === "channel.media_unavailable"
  )
}

/** attachmentErrorText 按附件错误码返回对应的本地化提示文字；无明确错误时返回空字符串。 */
function attachmentErrorText(att: ConversationAttachmentDTO, t: ReturnType<typeof useT>): string {
  if (att.error === "channel.media_too_large") return t("inbox.media_too_large")
  if (att.error === "filesystem.not_accepted") return t("inbox.media_unsupported_format")
  if (att.error === "channel.media_unavailable" || att.status === "unavailable") return t("inbox.media_unavailable")
  if (att.error) return t("inbox.media_fetch_failed")
  return ""
}

/** calcFetchProgress 计算拉取进度百分比（0-100，未知总大小时返回 null）及可读说明文本。 */
function calcFetchProgress(
  progress: AttachmentFetchProgress | undefined,
  fallbackSize: number,
  t: ReturnType<typeof useT>,
): { percent: number | null; label: string } {
  const total = progress?.total || fallbackSize || 0
  const loaded = progress?.loaded ?? 0
  if (total > 0 && loaded > 0) {
    const percent = Math.min(100, Math.round((loaded / total) * 100))
    return {
      percent,
      label: `${percent}% · ${formatFileSize(loaded)} / ${formatFileSize(total)}`,
    }
  }
  if (loaded > 0) {
    return { percent: null, label: formatFileSize(loaded) }
  }
  if (total > 0) {
    return { percent: 0, label: `${t("inbox.media_loading")} (${formatFileSize(total)})` }
  }
  return { percent: null, label: t("inbox.media_loading") }
}

/**
 * MessageAttachments 渲染消息或内部备注附带的图片、视频、音频/语音与文件附件：
 * 外部渠道未下载的视频和大文件先展示封面与元数据，点击后异步拉取并经会话实时频道展示进度，支持随时取消。
 */
export function MessageAttachments({
  conversationId,
  attachments,
  hasText,
  onPreview,
}: {
  conversationId: string
  attachments?: ConversationAttachmentDTO[]
  hasText: boolean
  onPreview: (image: LightboxImage) => void
}): ReactNode {
  const t = useT()
  const queryClient = useQueryClient()
  const [overrides, setOverrides] = useState<Record<string, ConversationAttachmentDTO>>({})
  const [pendingIds, setPendingIds] = useState<Record<string, boolean>>({})

  // 当服务端时间线刷新返回最新附件状态时，清除已过期的乐观覆写，确保终态（ready/remote/unavailable）立即生效。
  useEffect(() => {
    if (!attachments || attachments.length === 0) return
    setOverrides((prev) => {
      let changed = false
      const next = { ...prev }
      for (const att of attachments) {
        const ov = next[att.id]
        if (!ov) continue
        if (att.status !== ov.status || att.url !== ov.url || att.error !== ov.error) {
          delete next[att.id]
          changed = true
        }
      }
      return changed ? next : prev
    })
  }, [attachments])

  if (!attachments || attachments.length === 0) return null

  const resolved = attachments.map((a) => overrides[a.id] ?? a)
  const images = resolved.filter((a) => a.kind === "image")
  const videos = resolved.filter((a) => a.kind === "video")
  const audios = resolved.filter((a) => a.kind === "audio")
  const files = resolved.filter((a) => a.kind === "file")
  const cols = images.length === 1 ? 1 : images.length === 2 || images.length === 4 ? 2 : 3

  const fetchAttachment = async (att: ConversationAttachmentDTO): Promise<ConversationAttachmentDTO | null> => {
    if (pendingIds[att.id]) return null
    setPendingIds((prev) => ({ ...prev, [att.id]: true }))
    try {
      const updated = await tenantApi.conversation.attachmentFetch(conversationId, att.id)
      setOverrides((prev) => ({ ...prev, [att.id]: updated }))
      void queryClient.invalidateQueries({ queryKey: kit.queries.conversation.key() })
      return updated
    } catch (err) {
      notifyError(err)
      void queryClient.invalidateQueries({ queryKey: kit.queries.conversation.key() })
      return null
    } finally {
      setPendingIds((prev) => {
        const next = { ...prev }
        delete next[att.id]
        return next
      })
    }
  }

  const cancelAttachment = async (att: ConversationAttachmentDTO): Promise<void> => {
    if (pendingIds[att.id]) return
    setPendingIds((prev) => ({ ...prev, [att.id]: true }))
    try {
      clearAttachmentProgress(att.id)
      const updated = await tenantApi.conversation.attachmentFetchCancel(conversationId, att.id)
      setOverrides((prev) => ({ ...prev, [att.id]: updated }))
      void queryClient.invalidateQueries({ queryKey: kit.queries.conversation.key() })
    } catch (err) {
      notifyError(err)
    } finally {
      setPendingIds((prev) => {
        const next = { ...prev }
        delete next[att.id]
        return next
      })
    }
  }

  return (
    <Stack gap={6} mt={hasText ? 6 : 0}>
      {images.length > 0 && (
        <Box className="inbox-msg-images" data-cols={cols}>
          {images.map((img) => (
            <ImageAttachmentTile
              key={img.id}
              img={img}
              single={images.length === 1}
              busy={Boolean(pendingIds[img.id])}
              onPreview={onPreview}
              onFetch={() => void fetchAttachment(img)}
              onCancel={() => void cancelAttachment(img)}
            />
          ))}
        </Box>
      )}
      {videos.length > 0 && (
        <Stack gap={6}>
          {videos.map((v) => (
            <VideoAttachmentCard
              key={v.id}
              att={v}
              busy={Boolean(pendingIds[v.id])}
              onFetch={() => fetchAttachment(v)}
              onCancel={() => void cancelAttachment(v)}
            />
          ))}
        </Stack>
      )}
      {audios.length > 0 && (
        <Stack gap={4}>
          {audios.map((a) => (
            <AudioAttachmentCard
              key={a.id}
              att={a}
              busy={Boolean(pendingIds[a.id])}
              onFetch={() => void fetchAttachment(a)}
              onCancel={() => void cancelAttachment(a)}
            />
          ))}
        </Stack>
      )}
      {files.length > 0 && (
        <Stack gap={4}>
          {files.map((f) => (
            <FileAttachmentCard
              key={f.id}
              att={f}
              busy={Boolean(pendingIds[f.id])}
              onFetch={() => fetchAttachment(f)}
              onCancel={() => void cancelAttachment(f)}
            />
          ))}
        </Stack>
      )}
    </Stack>
  )
}

/** ImageAttachmentTile 渲染单张图片附件或未拉取占位图（支持实时进度与取消）。 */
function ImageAttachmentTile({
  img,
  single,
  busy,
  onPreview,
  onFetch,
  onCancel,
}: {
  img: ConversationAttachmentDTO
  single: boolean
  busy: boolean
  onPreview: (image: LightboxImage) => void
  onFetch: () => void
  onCancel: () => void
}): ReactNode {
  const t = useT()
  const progress = useAttachmentProgress(img.id)
  const singleStyle = single && img.width && img.height ? { aspectRatio: `${img.width} / ${img.height}` } : undefined
  const loading = busy || img.status === "pending" || img.status === "fetching"
  const permanentErr = isPermanentAttachmentError(img)
  const errText = attachmentErrorText(img, t)

  if (img.status === "ready" && img.url) {
    return (
      <UnstyledButton
        className="inbox-msg-img"
        data-single={single || undefined}
        style={singleStyle}
        onClick={() => onPreview({ src: img.url!, filename: img.filename })}
        aria-label={t("inbox.view_image")}
      >
        <img src={img.thumb_url || img.url} alt={img.filename} loading="lazy" />
      </UnstyledButton>
    )
  }

  const prog = loading ? calcFetchProgress(progress, img.size, t) : null

  return (
    <Box className="inbox-msg-img inbox-msg-img-placeholder" data-single={single || undefined} style={singleStyle}>
      {img.thumb_url && <img src={img.thumb_url} alt={img.filename} loading="lazy" />}
      <UnstyledButton
        className="inbox-media-overlay"
        disabled={busy || permanentErr}
        onClick={loading ? onCancel : onFetch}
        aria-label={loading ? t("inbox.media_cancel") : t("inbox.view_image")}
      >
        {loading ? (
          <Tooltip label={t("inbox.media_cancel")} openDelay={200}>
            <Box className="inbox-media-play-btn">
              <IconX size={18} />
            </Box>
          </Tooltip>
        ) : permanentErr ? (
          <IconAlertCircle size={18} />
        ) : img.error ? (
          <IconRefresh size={18} />
        ) : (
          <IconDownload size={18} />
        )}
        {loading && prog && (
          <Text size="xs" fw={500} className="inbox-media-hint">
            {prog.percent !== null ? `${prog.percent}%` : prog.label}
          </Text>
        )}
        {!loading && errText && (
          <Text size="xs" fw={500} className="inbox-media-hint">
            {errText}
          </Text>
        )}
      </UnstyledButton>
    </Box>
  )
}

/** VideoAttachmentCard 渲染视频封面预览卡片：未下载的远端视频点击后异步拉取并展示实时进度条与取消按钮，就绪后自动播放。 */
function VideoAttachmentCard({
  att,
  busy,
  onFetch,
  onCancel,
}: {
  att: ConversationAttachmentDTO
  busy: boolean
  onFetch: () => Promise<ConversationAttachmentDTO | null>
  onCancel: () => void
}): ReactNode {
  const t = useT()
  const progress = useAttachmentProgress(att.id)
  const [playing, setPlaying] = useState(false)
  const [autoPlayOnReady, setAutoPlayOnReady] = useState(false)

  const dur = formatDuration(att.duration_ms)
  const loading = busy || att.status === "pending" || att.status === "fetching"
  const permanentErr = isPermanentAttachmentError(att)
  const errText = attachmentErrorText(att, t)
  const ratio = att.width && att.height ? { aspectRatio: `${att.width} / ${att.height}` } : undefined

  useEffect(() => {
    if (autoPlayOnReady && att.status === "ready" && att.url) {
      setPlaying(true)
      setAutoPlayOnReady(false)
    } else if (autoPlayOnReady && !loading && att.status !== "ready") {
      setAutoPlayOnReady(false)
    }
  }, [autoPlayOnReady, att.status, att.url, loading])

  if (playing && att.status === "ready" && att.url) {
    return (
      <Box className="inbox-msg-video" style={ratio}>
        {/* biome-ignore lint/a11y/useMediaCaption: 用户上传的客服聊天短视频不包含外挂字幕轨 */}
        <video src={att.url} poster={att.thumb_url || undefined} controls autoPlay playsInline />
      </Box>
    )
  }

  const handleActivate = async () => {
    if (busy || permanentErr) return
    if (loading) {
      setAutoPlayOnReady(false)
      onCancel()
      return
    }
    if (att.status === "ready" && att.url) {
      setPlaying(true)
      return
    }
    setAutoPlayOnReady(true)
    const fetched = await onFetch()
    if (!fetched) {
      setAutoPlayOnReady(false)
    } else if (fetched.status === "ready" && fetched.url) {
      setPlaying(true)
      setAutoPlayOnReady(false)
    }
  }

  const prog = loading ? calcFetchProgress(progress, att.size, t) : null

  return (
    <Box className="inbox-msg-video" style={ratio}>
      {att.thumb_url ? (
        <img src={att.thumb_url} alt={att.filename} loading="lazy" />
      ) : (
        <Box className="inbox-msg-video-empty">
          <IconMovie size={28} stroke={1.6} />
        </Box>
      )}
      <UnstyledButton
        className="inbox-media-overlay"
        disabled={busy || permanentErr}
        onClick={() => void handleActivate()}
        aria-label={
          loading
            ? t("inbox.media_cancel")
            : att.status === "ready"
              ? t("inbox.media_play_video")
              : t("inbox.media_load_video")
        }
      >
        <Box className="inbox-media-play-btn">
          {loading ? (
            <Tooltip label={t("inbox.media_cancel")} openDelay={200}>
              <IconX size={20} />
            </Tooltip>
          ) : permanentErr ? (
            <IconAlertCircle size={20} />
          ) : att.status === "ready" ? (
            <IconPlayerPlay size={20} />
          ) : att.error || att.status === "unavailable" ? (
            <IconRefresh size={20} />
          ) : (
            <IconDownload size={20} />
          )}
        </Box>
        {loading && prog && (
          <Stack gap={4} align="center" className="inbox-media-progress-wrap">
            {prog.percent !== null ? (
              <Progress value={prog.percent} size={5} radius="xl" color="brand" className="inbox-media-progress" />
            ) : (
              <Loader size={14} color="white" />
            )}
            <Text size="xs" fw={500} className="inbox-media-hint">
              {prog.label}
            </Text>
          </Stack>
        )}
        {!loading && att.status !== "ready" && (
          <Text size="xs" fw={500} className="inbox-media-hint">
            {errText || t("inbox.media_load_video")}
          </Text>
        )}
      </UnstyledButton>
      <Group gap={6} className="inbox-msg-video-meta" wrap="nowrap">
        {dur && <span>{dur}</span>}
        {att.size > 0 && <span>{formatFileSize(att.size)}</span>}
      </Group>
      {att.status === "ready" && att.url && (
        <Tooltip label={t("inbox.download_file")}>
          <ActionIcon
            component="a"
            href={att.url}
            download={att.filename}
            target="_blank"
            rel="noopener noreferrer"
            size="sm"
            radius="xl"
            variant="filled"
            color="dark"
            className="inbox-msg-video-dl"
            aria-label={t("inbox.download_file")}
          >
            <IconDownload size={14} />
          </ActionIcon>
        </Tooltip>
      )}
    </Box>
  )
}

/** FileAttachmentCard 渲染文件附件卡片：已就绪直接下载，远端未拉取点击后异步拉取并展示内联进度条与取消按钮。 */
function FileAttachmentCard({
  att,
  busy,
  onFetch,
  onCancel,
}: {
  att: ConversationAttachmentDTO
  busy: boolean
  onFetch: () => Promise<ConversationAttachmentDTO | null>
  onCancel: () => void
}): ReactNode {
  const t = useT()
  const progress = useAttachmentProgress(att.id)
  const [openOnReady, setOpenOnReady] = useState(false)
  const loading = busy || att.status === "pending" || att.status === "fetching"
  const permanentErr = isPermanentAttachmentError(att)
  const errText = attachmentErrorText(att, t)

  useEffect(() => {
    if (openOnReady && att.status === "ready" && att.url) {
      setOpenOnReady(false)
      window.open(att.url, "_blank", "noopener,noreferrer")
    } else if (openOnReady && !loading && att.status !== "ready") {
      setOpenOnReady(false)
    }
  }, [openOnReady, att.status, att.url, loading])

  if (att.status === "ready" && att.url) {
    return (
      <a
        href={att.url}
        download={att.filename}
        target="_blank"
        rel="noopener noreferrer"
        className="inbox-msg-file"
        aria-label={t("inbox.download_file")}
      >
        <Box className="inbox-attach-file-icon" c="dimmed">
          {fileIcon(att.content_type, att.filename, 18)}
        </Box>
        <Box style={{ minWidth: 0, flex: 1 }}>
          <Tooltip label={att.filename} openDelay={350}>
            <Text size="xs" fw={500} truncate>
              {att.filename}
            </Text>
          </Tooltip>
          <Text size="xs" c="dimmed">
            {formatFileSize(att.size)}
          </Text>
        </Box>
        <Box className="inbox-attach-file-icon" c="dimmed">
          <IconDownload size={16} />
        </Box>
      </a>
    )
  }

  const prog = loading ? calcFetchProgress(progress, att.size, t) : null

  return (
    <Group gap={8} wrap="nowrap" className="inbox-msg-file">
      <UnstyledButton
        style={{ display: "flex", alignItems: "center", gap: 8, minWidth: 0, flex: 1, textAlign: "left" }}
        disabled={loading || permanentErr}
        onClick={async () => {
          setOpenOnReady(true)
          const res = await onFetch()
          if (!res) {
            setOpenOnReady(false)
          } else if (res.status === "ready" && res.url) {
            setOpenOnReady(false)
            window.open(res.url, "_blank", "noopener,noreferrer")
          }
        }}
      >
        <Box className="inbox-attach-file-icon" c={permanentErr || att.error ? "red" : "dimmed"}>
          {loading ? (
            <Loader size={15} />
          ) : permanentErr ? (
            <IconAlertCircle size={16} />
          ) : (
            fileIcon(att.content_type, att.filename, 18)
          )}
        </Box>
        <Box style={{ minWidth: 0, flex: 1 }}>
          <Tooltip label={att.filename} openDelay={350}>
            <Text size="xs" fw={500} truncate>
              {att.filename}
            </Text>
          </Tooltip>
          <Text size="xs" c={permanentErr || att.error ? "red" : "dimmed"} truncate>
            {loading && prog
              ? prog.label
              : errText
                ? [att.size > 0 ? formatFileSize(att.size) : "", errText].filter(Boolean).join(" · ")
                : `${formatFileSize(att.size)} · ${t("inbox.media_load_file")}`}
          </Text>
          {loading && prog && prog.percent !== null && (
            <Progress value={prog.percent} size={4} radius="xl" color="brand" mt={4} />
          )}
        </Box>
      </UnstyledButton>
      {loading ? (
        <Tooltip label={t("inbox.media_cancel")}>
          <ActionIcon size="xs" variant="subtle" color="gray" disabled={busy} onClick={onCancel} aria-label={t("inbox.media_cancel")}>
            <IconX size={14} />
          </ActionIcon>
        </Tooltip>
      ) : !permanentErr ? (
        <Box className="inbox-attach-file-icon" c="dimmed">
          {att.error || att.status === "unavailable" ? <IconRefresh size={16} /> : <IconDownload size={16} />}
        </Box>
      ) : null}
    </Group>
  )
}

/** AudioAttachmentCard 渲染语音条或音频附件卡片，就绪后提供内联播放器，拉取中展示实时进度与取消按钮。 */
function AudioAttachmentCard({
  att,
  busy,
  onFetch,
  onCancel,
}: {
  att: ConversationAttachmentDTO
  busy: boolean
  onFetch: () => void
  onCancel: () => void
}): ReactNode {
  const t = useT()
  const progress = useAttachmentProgress(att.id)
  const dur = formatDuration(att.duration_ms)
  const title = att.is_voice ? t("inbox.media_voice") : att.filename || t("inbox.media_play_audio")
  const loading = busy || att.status === "pending" || att.status === "fetching"
  const permanentErr = isPermanentAttachmentError(att)
  const errText = attachmentErrorText(att, t)

  if (att.status === "ready" && att.url) {
    return (
      <Box className="inbox-msg-audio">
        <Group gap={6} wrap="nowrap" mb={4}>
          <Box className="inbox-attach-file-icon" c="brand">
            {att.is_voice ? <IconMicrophone size={16} /> : <IconMusic size={16} />}
          </Box>
          <Text size="xs" fw={500} truncate style={{ flex: 1 }}>
            {title}
          </Text>
          {dur && (
            <Text size="xs" c="dimmed" style={{ fontVariantNumeric: "tabular-nums" }}>
              {dur}
            </Text>
          )}
          <Tooltip label={t("inbox.download_file")}>
            <ActionIcon
              component="a"
              href={att.url}
              download={att.filename}
              target="_blank"
              rel="noopener noreferrer"
              size="xs"
              variant="subtle"
              color="gray"
              aria-label={t("inbox.download_file")}
            >
              <IconDownload size={14} />
            </ActionIcon>
          </Tooltip>
        </Group>
        {/* biome-ignore lint/a11y/useMediaCaption: 聊天语音与音频附件无外挂字幕 */}
        <audio controls preload="metadata" src={att.url} className="inbox-audio-player" />
      </Box>
    )
  }

  const prog = loading ? calcFetchProgress(progress, att.size, t) : null

  return (
    <Group gap={8} wrap="nowrap" className="inbox-msg-file">
      <UnstyledButton
        style={{ display: "flex", alignItems: "center", gap: 8, minWidth: 0, flex: 1, textAlign: "left" }}
        disabled={loading || permanentErr}
        onClick={onFetch}
      >
        <Box className="inbox-attach-file-icon" c={permanentErr || att.error ? "red" : "brand"}>
          {loading ? (
            <Loader size={15} />
          ) : permanentErr ? (
            <IconAlertCircle size={16} />
          ) : att.is_voice ? (
            <IconMicrophone size={16} />
          ) : (
            <IconMusic size={16} />
          )}
        </Box>
        <Box style={{ minWidth: 0, flex: 1 }}>
          <Text size="xs" fw={500} truncate>
            {title}
          </Text>
          <Text size="xs" c={permanentErr || att.error ? "red" : "dimmed"} truncate>
            {loading && prog
              ? prog.label
              : errText || [dur, att.size > 0 ? formatFileSize(att.size) : ""].filter(Boolean).join(" · ")}
          </Text>
          {loading && prog && prog.percent !== null && (
            <Progress value={prog.percent} size={4} radius="xl" color="brand" mt={4} />
          )}
        </Box>
      </UnstyledButton>
      {loading ? (
        <Tooltip label={t("inbox.media_cancel")}>
          <ActionIcon size="xs" variant="subtle" color="gray" disabled={busy} onClick={onCancel} aria-label={t("inbox.media_cancel")}>
            <IconX size={14} />
          </ActionIcon>
        </Tooltip>
      ) : !permanentErr ? (
        <Box className="inbox-attach-file-icon" c="dimmed">
          {att.error || att.status === "unavailable" ? <IconRefresh size={16} /> : <IconDownload size={16} />}
        </Box>
      ) : null}
    </Group>
  )
}
