import { ActionIcon, Box, Group, Loader, Text, UnstyledButton } from "@mantine/core"
import {
  IconCheck,
  IconChevronLeft,
  IconChevronRight,
  IconCopy,
  IconDownload,
  IconPlayerPause,
  IconPlayerPlay,
  IconRefresh,
  IconRotateClockwise,
  IconShare2,
  IconVolume,
  IconVolumeOff,
  IconX,
} from "@tabler/icons-react"
import { useT } from "@go-tenon/ui/core"
import {
  type PointerEvent as ReactPointerEvent,
  type ReactNode,
  type SyntheticEvent,
  type WheelEvent as ReactWheelEvent,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
} from "react"
import { createPortal } from "react-dom"
import { setFullscreen } from "../host"
import {
  copyMediaLink,
  detectMediaCapabilities,
  type MediaActionOutcome,
  type MediaGalleryItem,
  saveMediaFile,
  shareMediaFile,
  toHostMediaPayload,
} from "./media"

/** MediaViewerProps 是统一全屏媒体查看器的属性。 */
export interface MediaViewerProps {
  /** 画廊中的全部图片与视频列表。 */
  items: MediaGalleryItem[]
  /** 当前展示的下标；为 null 时关闭查看器。 */
  index: number | null
  /** 切换当前展示的下标。 */
  onIndexChange: (nextIndex: number) => void
  /** 关闭查看器。 */
  onClose: () => void
}

/** PLAYBACK_RATES 是视频自绘播放器循环切换的倍速档位。 */
const PLAYBACK_RATES = [1, 1.25, 1.5, 2] as const

/** MIN_SCALE / MAX_SCALE / DOUBLE_TAP_SCALE 是图片捏合与双击缩放的边界值。 */
const MIN_SCALE = 1
const MAX_SCALE = 5
const DOUBLE_TAP_SCALE = 2.5

/** formatSeconds 将秒数格式化为 m:ss 或 h:mm:ss。 */
function formatSeconds(sec: number): string {
  if (!Number.isFinite(sec) || sec < 0) return "0:00"
  const whole = Math.floor(sec)
  const h = Math.floor(whole / 3600)
  const m = Math.floor((whole % 3600) / 60)
  const s = whole % 60
  if (h > 0) return `${h}:${String(m).padStart(2, "0")}:${String(s).padStart(2, "0")}`
  return `${m}:${String(s).padStart(2, "0")}`
}

/** clamp 将数值限制在 [min, max] 范围内。 */
function clamp(v: number, min: number, max: number): number {
  return Math.max(min, Math.min(max, v))
}

/**
 * MediaViewer 是面向移动端 WebView、嵌入浮窗与独立浏览器的统一全屏沉浸式媒体画廊：
 *   - 图片与视频同流左右切换，桌面浮窗触发宿主逃逸铺满浏览器视口；
 *   - 图片支持双指捏合缩放、双击缩放、单指拖拽、滚轮缩放、左右切图与下滑跟手关闭；
 *   - 视频采用自绘全屏播控条与 90° 横屏旋转模式，在任意 WebView 中提供一致全屏播放体验；
 *   - 底部按当前宿主能力提供保存、分享与复制链接，并即时反馈操作结果。
 */
export function MediaViewer({ items, index, onIndexChange, onClose }: MediaViewerProps): ReactNode {
  const t = useT()
  const opened = index !== null && index >= 0 && index < items.length
  const current = opened ? items[index] : null
  const caps = useMemo(() => detectMediaCapabilities(), [])

  const [chromeVisible, setChromeVisible] = useState(true)
  const [busyAction, setBusyAction] = useState<"save" | "share" | null>(null)
  const [toast, setToast] = useState<string | null>(null)
  const [copiedFlag, setCopiedFlag] = useState(false)
  const [dismissOffsetY, setDismissOffsetY] = useState(0)
  const [swipeOffsetX, setSwipeOffsetX] = useState(0)
  const toastTimerRef = useRef<number | null>(null)
  const copiedTimerRef = useRef<number | null>(null)

  const showToast = useCallback((message: string) => {
    setToast(message)
    if (toastTimerRef.current !== null) window.clearTimeout(toastTimerRef.current)
    toastTimerRef.current = window.setTimeout(() => {
      setToast(null)
      toastTimerRef.current = null
    }, 2600)
  }, [])

  // 打开查看器时通知宿主进入全屏逃逸模式，关闭或卸载时恢复。
  useEffect(() => {
    if (!opened) return
    setFullscreen(true)
    setChromeVisible(true)
    setDismissOffsetY(0)
    setSwipeOffsetX(0)
    return () => {
      setFullscreen(false)
    }
  }, [opened])

  // 清理定时器避免组件卸载后状态更新。
  useEffect(
    () => () => {
      if (toastTimerRef.current !== null) window.clearTimeout(toastTimerRef.current)
      if (copiedTimerRef.current !== null) window.clearTimeout(copiedTimerRef.current)
    },
    [],
  )

  const hasPrev = opened && index > 0
  const hasNext = opened && index < items.length - 1

  const goPrev = useCallback(() => {
    if (hasPrev && index !== null) {
      setSwipeOffsetX(0)
      onIndexChange(index - 1)
    }
  }, [hasPrev, index, onIndexChange])

  const goNext = useCallback(() => {
    if (hasNext && index !== null) {
      setSwipeOffsetX(0)
      onIndexChange(index + 1)
    }
  }, [hasNext, index, onIndexChange])

  // 键盘导航：Esc 关闭，左右方向键切换上下项。
  useEffect(() => {
    if (!opened) return
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault()
        onClose()
      } else if (e.key === "ArrowLeft") {
        e.preventDefault()
        goPrev()
      } else if (e.key === "ArrowRight") {
        e.preventDefault()
        goNext()
      }
    }
    window.addEventListener("keydown", onKeyDown)
    return () => window.removeEventListener("keydown", onKeyDown)
  }, [opened, onClose, goPrev, goNext])

  const notifyOutcome = useCallback(
    (outcome: MediaActionOutcome) => {
      if (outcome === "cancelled") return
      if (outcome === "saved") showToast(t("media.saved_hint"))
      else if (outcome === "shared") showToast(t("media.shared_hint"))
      else if (outcome === "copied") showToast(t("media.copied_open_hint"))
      else if (outcome === "hint_long_press") showToast(t("media.long_press_hint"))
      else showToast(t("media.action_failed"))
    },
    [showToast, t],
  )

  const handleSave = useCallback(async () => {
    if (!current || busyAction) return
    setBusyAction("save")
    try {
      const outcome = await saveMediaFile(toHostMediaPayload(current))
      notifyOutcome(outcome)
    } finally {
      setBusyAction(null)
    }
  }, [busyAction, current, notifyOutcome])

  const handleShare = useCallback(async () => {
    if (!current || busyAction) return
    setBusyAction("share")
    try {
      const outcome = await shareMediaFile(toHostMediaPayload(current))
      notifyOutcome(outcome)
    } finally {
      setBusyAction(null)
    }
  }, [busyAction, current, notifyOutcome])

  const handleCopy = useCallback(async () => {
    if (!current) return
    const ok = await copyMediaLink(toHostMediaPayload(current))
    if (ok) {
      setCopiedFlag(true)
      showToast(t("media.link_copied"))
      if (copiedTimerRef.current !== null) window.clearTimeout(copiedTimerRef.current)
      copiedTimerRef.current = window.setTimeout(() => {
        setCopiedFlag(false)
        copiedTimerRef.current = null
      }, 1800)
    } else {
      showToast(t("media.action_failed"))
    }
  }, [current, showToast, t])

  if (!opened || !current || typeof document === "undefined") return null

  const dismissProgress = clamp(Math.abs(dismissOffsetY) / 260, 0, 1)
  const backdropOpacity = 1 - dismissProgress * 0.65
  // 在无桥且无 Web Share 的受限 Android WebView 查看图片时，隐藏无效下载按钮，改由长按提示和复制链接承接。
  const showSaveButton = !(caps.restrictedWebView && !caps.webShare && current.kind === "image")
  const showShareButton = caps.nativeShare || caps.webShare
  const showLongPressHint = caps.restrictedWebView && current.kind === "image"

  return createPortal(
    <Box
      className="w-media-viewer"
      role="dialog"
      aria-modal="true"
      aria-label={current.filename}
      style={{ ["--w-mv-backdrop-opacity" as string]: String(backdropOpacity) }}
    >
      <Box className="w-mv-backdrop" onClick={onClose} />

      <Box className="w-mv-topbar w-safe-top" data-hidden={!chromeVisible || undefined}>
        <Box style={{ minWidth: 0, flex: 1 }}>
          <Text size="sm" fw={500} c="white" truncate>
            {current.filename}
          </Text>
          {items.length > 1 && (
            <Text size="xs" className="w-mv-counter">
              {index + 1} / {items.length}
            </Text>
          )}
        </Box>
        <ActionIcon
          size={36}
          radius="xl"
          variant="subtle"
          className="w-mv-icon-btn"
          onClick={onClose}
          aria-label={t("media.close")}
        >
          <IconX size={20} />
        </ActionIcon>
      </Box>

      {hasPrev && (
        <ActionIcon
          size={40}
          radius="xl"
          variant="subtle"
          className="w-mv-nav w-mv-nav-prev"
          data-hidden={!chromeVisible || undefined}
          onClick={goPrev}
          aria-label={t("media.prev")}
        >
          <IconChevronLeft size={22} />
        </ActionIcon>
      )}
      {hasNext && (
        <ActionIcon
          size={40}
          radius="xl"
          variant="subtle"
          className="w-mv-nav w-mv-nav-next"
          data-hidden={!chromeVisible || undefined}
          onClick={goNext}
          aria-label={t("media.next")}
        >
          <IconChevronRight size={22} />
        </ActionIcon>
      )}

      <Box
        className="w-mv-stage"
        style={{
          transform:
            dismissOffsetY !== 0
              ? `translate3d(0, ${dismissOffsetY}px, 0) scale(${1 - dismissProgress * 0.14})`
              : swipeOffsetX !== 0
                ? `translate3d(${swipeOffsetX}px, 0, 0)`
                : undefined,
        }}
      >
        {current.kind === "image" ? (
          <ImageStage
            key={current.id}
            item={current}
            hasPrev={hasPrev}
            hasNext={hasNext}
            onPrev={goPrev}
            onNext={goNext}
            onDismiss={onClose}
            onDismissOffset={setDismissOffsetY}
            onSwipeOffset={setSwipeOffsetX}
            onToggleChrome={() => setChromeVisible((v) => !v)}
          />
        ) : (
          <VideoStage
            key={current.id}
            item={current}
            chromeVisible={chromeVisible}
            onToggleChrome={() => setChromeVisible((v) => !v)}
          />
        )}
      </Box>

      {toast && (
        <Box className="w-mv-toast" role="status" aria-live="polite">
          <Text size="xs" c="white">
            {toast}
          </Text>
        </Box>
      )}

      <Box className="w-mv-bottombar w-safe-bottom" data-hidden={!chromeVisible || undefined}>
        {showLongPressHint && (
          <Text size="xs" className="w-mv-hint" mb={6} ta="center">
            {t("media.long_press_hint")}
          </Text>
        )}
        <Group justify="center" gap="sm" wrap="nowrap">
          {showSaveButton && (
            <UnstyledButton
              className="w-mv-action"
              disabled={busyAction !== null}
              onClick={() => void handleSave()}
              aria-label={t("media.save")}
            >
              {busyAction === "save" ? <Loader size={15} color="white" /> : <IconDownload size={16} />}
              <span>{t("media.save")}</span>
            </UnstyledButton>
          )}
          {showShareButton && (
            <UnstyledButton
              className="w-mv-action"
              disabled={busyAction !== null}
              onClick={() => void handleShare()}
              aria-label={t("media.share")}
            >
              {busyAction === "share" ? <Loader size={15} color="white" /> : <IconShare2 size={16} />}
              <span>{t("media.share")}</span>
            </UnstyledButton>
          )}
          <UnstyledButton className="w-mv-action" onClick={() => void handleCopy()} aria-label={t("media.copy_link")}>
            {copiedFlag ? <IconCheck size={16} /> : <IconCopy size={16} />}
            <span>{t(copiedFlag ? "media.copied_short" : "media.copy_link")}</span>
          </UnstyledButton>
        </Group>
      </Box>
    </Box>,
    document.body,
  )
}

/** ImageStage 承载单张图片的双指捏合缩放、双击放大、拖拽平移、滚轮缩放、左右切图与下滑关闭手势。 */
function ImageStage({
  item,
  hasPrev,
  hasNext,
  onPrev,
  onNext,
  onDismiss,
  onDismissOffset,
  onSwipeOffset,
  onToggleChrome,
}: {
  item: MediaGalleryItem
  hasPrev: boolean
  hasNext: boolean
  onPrev: () => void
  onNext: () => void
  onDismiss: () => void
  onDismissOffset: (dy: number) => void
  onSwipeOffset: (dx: number) => void
  onToggleChrome: () => void
}): ReactNode {
  const t = useT()
  const stageRef = useRef<HTMLDivElement>(null)
  const [scale, setScale] = useState(1)
  const [tx, setTx] = useState(0)
  const [ty, setTy] = useState(0)
  const [animating, setAnimating] = useState(false)
  const [loaded, setLoaded] = useState(false)
  const [errored, setErrored] = useState(false)

  const stateRef = useRef({ scale: 1, tx: 0, ty: 0 })
  stateRef.current = { scale, tx, ty }

  const pointersRef = useRef<Map<number, { x: number; y: number }>>(new Map())
  const gestureRef = useRef<{
    mode: "none" | "pan" | "swipe-x" | "dismiss-y" | "pinch"
    startX: number
    startY: number
    startTx: number
    startTy: number
    startScale: number
    startDist: number
    startMidX: number
    startMidY: number
    startTime: number
    moved: boolean
  }>({
    mode: "none",
    startX: 0,
    startY: 0,
    startTx: 0,
    startTy: 0,
    startScale: 1,
    startDist: 0,
    startMidX: 0,
    startMidY: 0,
    startTime: 0,
    moved: false,
  })
  const lastTapRef = useRef<{ time: number; x: number; y: number; timer: number | null }>({
    time: 0,
    x: 0,
    y: 0,
    timer: null,
  })

  // 将平移量约束在当前缩放倍率的可视边界内，防止图片被拖出屏幕。
  const clampTranslation = useCallback((nextTx: number, nextTy: number, nextScale: number) => {
    const el = stageRef.current
    if (!el || nextScale <= 1) return { x: 0, y: 0 }
    const maxX = ((el.clientWidth || window.innerWidth) * (nextScale - 1)) / 2
    const maxY = ((el.clientHeight || window.innerHeight) * (nextScale - 1)) / 2
    return {
      x: clamp(nextTx, -maxX, maxX),
      y: clamp(nextTy, -maxY, maxY),
    }
  }, [])

  const applyZoomAt = useCallback(
    (nextScale: number, clientX: number, clientY: number, smooth: boolean) => {
      const clampedScale = clamp(nextScale, MIN_SCALE, MAX_SCALE)
      const rect = stageRef.current?.getBoundingClientRect()
      const cx = rect ? rect.left + rect.width / 2 : window.innerWidth / 2
      const cy = rect ? rect.top + rect.height / 2 : window.innerHeight / 2
      const prev = stateRef.current
      if (clampedScale <= 1) {
        setAnimating(smooth)
        setScale(1)
        setTx(0)
        setTy(0)
        return
      }
      const ratio = clampedScale / prev.scale
      const rawX = prev.tx * ratio + (clientX - cx) * (1 - ratio)
      const rawY = prev.ty * ratio + (clientY - cy) * (1 - ratio)
      const bounded = clampTranslation(rawX, rawY, clampedScale)
      setAnimating(smooth)
      setScale(clampedScale)
      setTx(bounded.x)
      setTy(bounded.y)
    },
    [clampTranslation],
  )

  // 键盘缩放快捷键（+ / - / 0）。
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      const cx = window.innerWidth / 2
      const cy = window.innerHeight / 2
      if (e.key === "+" || e.key === "=") {
        e.preventDefault()
        applyZoomAt(stateRef.current.scale * 1.35, cx, cy, true)
      } else if (e.key === "-") {
        e.preventDefault()
        applyZoomAt(stateRef.current.scale / 1.35, cx, cy, true)
      } else if (e.key === "0") {
        e.preventDefault()
        applyZoomAt(1, cx, cy, true)
      }
    }
    window.addEventListener("keydown", onKeyDown)
    return () => window.removeEventListener("keydown", onKeyDown)
  }, [applyZoomAt])

  useEffect(
    () => () => {
      if (lastTapRef.current.timer !== null) window.clearTimeout(lastTapRef.current.timer)
    },
    [],
  )

  const handleWheel = (e: ReactWheelEvent<HTMLDivElement>) => {
    if (Math.abs(e.deltaY) < 1) return
    e.preventDefault()
    const factor = e.deltaY < 0 ? 1.18 : 1 / 1.18
    applyZoomAt(stateRef.current.scale * factor, e.clientX, e.clientY, false)
  }

  const handlePointerDown = (e: ReactPointerEvent<HTMLDivElement>) => {
    // 鼠标右键保留浏览器默认上下文菜单，便于桌面端复制或另存图片。
    if (e.pointerType === "mouse" && e.button !== 0) return
    pointersRef.current.set(e.pointerId, { x: e.clientX, y: e.clientY })
    setAnimating(false)

    if (pointersRef.current.size === 2) {
      const pts = [...pointersRef.current.values()]
      const dist = Math.hypot(pts[1].x - pts[0].x, pts[1].y - pts[0].y)
      gestureRef.current = {
        mode: "pinch",
        startX: 0,
        startY: 0,
        startTx: stateRef.current.tx,
        startTy: stateRef.current.ty,
        startScale: stateRef.current.scale,
        startDist: Math.max(1, dist),
        startMidX: (pts[0].x + pts[1].x) / 2,
        startMidY: (pts[0].y + pts[1].y) / 2,
        startTime: Date.now(),
        moved: true,
      }
      return
    }

    if (pointersRef.current.size === 1) {
      gestureRef.current = {
        mode: stateRef.current.scale > 1 ? "pan" : "none",
        startX: e.clientX,
        startY: e.clientY,
        startTx: stateRef.current.tx,
        startTy: stateRef.current.ty,
        startScale: stateRef.current.scale,
        startDist: 0,
        startMidX: e.clientX,
        startMidY: e.clientY,
        startTime: Date.now(),
        moved: false,
      }
    }
  }

  const handlePointerMove = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (!pointersRef.current.has(e.pointerId)) return
    pointersRef.current.set(e.pointerId, { x: e.clientX, y: e.clientY })
    const g = gestureRef.current

    if (g.mode === "pinch" && pointersRef.current.size >= 2) {
      const pts = [...pointersRef.current.values()]
      const dist = Math.hypot(pts[1].x - pts[0].x, pts[1].y - pts[0].y)
      const midX = (pts[0].x + pts[1].x) / 2
      const midY = (pts[0].y + pts[1].y) / 2
      const nextScale = clamp(g.startScale * (dist / g.startDist), MIN_SCALE, MAX_SCALE)
      const rect = stageRef.current?.getBoundingClientRect()
      const cx = rect ? rect.left + rect.width / 2 : window.innerWidth / 2
      const cy = rect ? rect.top + rect.height / 2 : window.innerHeight / 2
      const ratio = nextScale / g.startScale
      const rawX = g.startTx * ratio + (midX - cx) - (g.startMidX - cx) * ratio
      const rawY = g.startTy * ratio + (midY - cy) - (g.startMidY - cy) * ratio
      const bounded = clampTranslation(rawX, rawY, nextScale)
      setScale(nextScale)
      setTx(bounded.x)
      setTy(bounded.y)
      return
    }

    if (pointersRef.current.size !== 1) return
    const dx = e.clientX - g.startX
    const dy = e.clientY - g.startY
    if (!g.moved && Math.hypot(dx, dy) > 8) {
      g.moved = true
      if (g.mode === "none") {
        // 原始比例下按首段位移方向锁定为水平切图或垂直下拉关闭，避免手势冲突。
        if (Math.abs(dx) > Math.abs(dy) && (hasPrev || hasNext)) {
          g.mode = "swipe-x"
        } else if (dy > 0) {
          g.mode = "dismiss-y"
        }
      }
    }

    if (g.mode === "pan") {
      const bounded = clampTranslation(g.startTx + dx, g.startTy + dy, stateRef.current.scale)
      setTx(bounded.x)
      setTy(bounded.y)
    } else if (g.mode === "swipe-x") {
      const resisted = (dx > 0 && !hasPrev) || (dx < 0 && !hasNext) ? dx * 0.25 : dx
      onSwipeOffset(resisted)
    } else if (g.mode === "dismiss-y") {
      onDismissOffset(Math.max(0, dy))
    }
  }

  const handlePointerEnd = (e: ReactPointerEvent<HTMLDivElement>) => {
    pointersRef.current.delete(e.pointerId)
    const g = gestureRef.current

    // 双指松开一只手指时，若仍有另一只手指按下则平滑过渡到单指拖拽，不触发点击判定。
    if (g.mode === "pinch") {
      if (pointersRef.current.size === 1) {
        const [pt] = [...pointersRef.current.values()]
        gestureRef.current = {
          ...g,
          mode: stateRef.current.scale > 1 ? "pan" : "none",
          startX: pt.x,
          startY: pt.y,
          startTx: stateRef.current.tx,
          startTy: stateRef.current.ty,
          moved: true,
        }
      } else {
        g.mode = "none"
        if (stateRef.current.scale <= 1.02) {
          applyZoomAt(1, e.clientX, e.clientY, true)
        }
      }
      return
    }

    const dx = e.clientX - g.startX
    const dy = e.clientY - g.startY
    const elapsed = Math.max(1, Date.now() - g.startTime)

    if (g.mode === "swipe-x") {
      const velocity = Math.abs(dx) / elapsed
      onSwipeOffset(0)
      if ((dx > 64 || (dx > 28 && velocity > 0.35)) && hasPrev) onPrev()
      else if ((dx < -64 || (dx < -28 && velocity > 0.35)) && hasNext) onNext()
    } else if (g.mode === "dismiss-y") {
      const velocity = dy / elapsed
      if (dy > 96 || (dy > 44 && velocity > 0.45)) {
        onDismiss()
      } else {
        onDismissOffset(0)
      }
    } else if (!g.moved && elapsed < 380) {
      // 区分单击（切换控制条显隐）与双击（1x ↔ 2.5x 缩放）。
      const now = Date.now()
      const last = lastTapRef.current
      if (now - last.time < 280 && Math.hypot(e.clientX - last.x, e.clientY - last.y) < 36) {
        if (last.timer !== null) {
          window.clearTimeout(last.timer)
          last.timer = null
        }
        last.time = 0
        const nextScale = stateRef.current.scale > 1.1 ? 1 : DOUBLE_TAP_SCALE
        applyZoomAt(nextScale, e.clientX, e.clientY, true)
      } else {
        last.time = now
        last.x = e.clientX
        last.y = e.clientY
        last.timer = window.setTimeout(() => {
          last.timer = null
          onToggleChrome()
        }, 260)
      }
    }

    g.mode = "none"
  }

  return (
    <Box
      ref={stageRef}
      className="w-mv-image-stage"
      onWheel={handleWheel}
      onPointerDown={handlePointerDown}
      onPointerMove={handlePointerMove}
      onPointerUp={handlePointerEnd}
      onPointerCancel={handlePointerEnd}
    >
      {!loaded && !errored && (
        <Box className="w-mv-center-indicator">
          <Loader color="white" size="sm" />
        </Box>
      )}
      {errored ? (
        <Box className="w-mv-error">
          <Text size="sm" c="white">
            {t("chat.media_unavailable")}
          </Text>
        </Box>
      ) : (
        <img
          src={item.url}
          alt={item.filename}
          draggable={false}
          className="w-mv-image"
          data-animating={animating || undefined}
          style={{ transform: `translate3d(${tx}px, ${ty}px, 0) scale(${scale})` }}
          onLoad={() => setLoaded(true)}
          onError={() => setErrored(true)}
        />
      )}
    </Box>
  )
}

/**
 * VideoStage 是自绘控制条的全屏视频播放器：
 * 通过网页全屏视口提供进度拖动、缓冲指示、倍速切换、静音与一键 90° 横屏旋转。
 */
function VideoStage({
  item,
  chromeVisible,
  onToggleChrome,
}: {
  item: MediaGalleryItem
  chromeVisible: boolean
  onToggleChrome: () => void
}): ReactNode {
  const t = useT()
  const videoRef = useRef<HTMLVideoElement>(null)
  const barRef = useRef<HTMLDivElement>(null)
  const [playing, setPlaying] = useState(false)
  const [buffering, setBuffering] = useState(true)
  const [errored, setErrored] = useState(false)
  const [muted, setMuted] = useState(false)
  const [rotated, setRotated] = useState(false)
  const [rateIdx, setRateIdx] = useState(0)
  const [currentTime, setCurrentTime] = useState(0)
  const [duration, setDuration] = useState(item.durationMs ? item.durationMs / 1000 : 0)
  const [bufferedEnd, setBufferedEnd] = useState(0)
  const seekingRef = useRef(false)

  const togglePlay = useCallback(() => {
    const v = videoRef.current
    if (!v || errored) return
    if (v.paused || v.ended) {
      void v.play().catch(() => {
        // 部分 WebView 在无手势或需静音时阻止自动播放，保持暂停态等待再次点击。
      })
    } else {
      v.pause()
    }
  }, [errored])

  const cycleRate = () => {
    const next = (rateIdx + 1) % PLAYBACK_RATES.length
    setRateIdx(next)
    if (videoRef.current) videoRef.current.playbackRate = PLAYBACK_RATES[next]
  }

  const toggleMute = () => {
    const next = !muted
    setMuted(next)
    if (videoRef.current) videoRef.current.muted = next
  }

  const retryLoad = () => {
    const v = videoRef.current
    if (!v) return
    setErrored(false)
    setBuffering(true)
    v.load()
    void v.play().catch(() => {})
  }

  // 空格键快捷播放/暂停。
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === " ") {
        e.preventDefault()
        togglePlay()
      }
    }
    window.addEventListener("keydown", onKeyDown)
    return () => window.removeEventListener("keydown", onKeyDown)
  }, [togglePlay])

  const seekByClientX = useCallback((clientX: number, clientY: number) => {
    const bar = barRef.current
    const v = videoRef.current
    if (!bar || !v || !Number.isFinite(v.duration) || v.duration <= 0) return
    const rect = bar.getBoundingClientRect()
    // 90° 顺时针旋转时进度条的视觉横向对应屏幕纵轴。
    const ratio = rotated
      ? clamp((clientY - rect.top) / Math.max(1, rect.height), 0, 1)
      : clamp((clientX - rect.left) / Math.max(1, rect.width), 0, 1)
    const next = ratio * v.duration
    v.currentTime = next
    setCurrentTime(next)
  }, [rotated])

  const handleProgressDown = (e: ReactPointerEvent<HTMLDivElement>) => {
    e.stopPropagation()
    seekingRef.current = true
    e.currentTarget.setPointerCapture(e.pointerId)
    seekByClientX(e.clientX, e.clientY)
  }

  const handleProgressMove = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (!seekingRef.current) return
    e.stopPropagation()
    seekByClientX(e.clientX, e.clientY)
  }

  const handleProgressUp = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (!seekingRef.current) return
    e.stopPropagation()
    seekingRef.current = false
  }

  const handleTimeUpdate = (e: SyntheticEvent<HTMLVideoElement>) => {
    const v = e.currentTarget
    if (!seekingRef.current) setCurrentTime(v.currentTime)
    if (v.buffered.length > 0) {
      setBufferedEnd(v.buffered.end(v.buffered.length - 1))
    }
  }

  const progressPct = duration > 0 ? clamp((currentTime / duration) * 100, 0, 100) : 0
  const bufferedPct = duration > 0 ? clamp((bufferedEnd / duration) * 100, 0, 100) : 0
  const rate = PLAYBACK_RATES[rateIdx]

  return (
    <Box className="w-mv-video-stage" data-rotated={rotated || undefined} onClick={onToggleChrome}>
      <Box className="w-mv-video-frame">
        {/* biome-ignore lint/a11y/useMediaCaption: 聊天短视频无外挂字幕 */}
        <video
          ref={videoRef}
          src={item.url}
          poster={item.thumbUrl || undefined}
          className="w-mv-video"
          playsInline
          autoPlay
          muted={muted}
          preload="metadata"
          controls={false}
          onPlay={() => {
            setPlaying(true)
            setBuffering(false)
          }}
          onPause={() => setPlaying(false)}
          onWaiting={() => setBuffering(true)}
          onCanPlay={() => setBuffering(false)}
          onLoadedMetadata={(e) => {
            const d = e.currentTarget.duration
            if (Number.isFinite(d) && d > 0) setDuration(d)
            e.currentTarget.playbackRate = rate
          }}
          onTimeUpdate={handleTimeUpdate}
          onEnded={() => setPlaying(false)}
          onError={() => {
            setBuffering(false)
            setPlaying(false)
            setErrored(true)
          }}
        />

        {buffering && !errored && (
          <Box className="w-mv-center-indicator">
            <Loader color="white" size="sm" />
          </Box>
        )}

        {errored && (
          <Box className="w-mv-error" onClick={(e) => e.stopPropagation()}>
            <Text size="sm" c="white" mb="xs">
              {t("chat.media_unavailable")}
            </Text>
            <UnstyledButton className="w-mv-action" onClick={retryLoad}>
              <IconRefresh size={15} />
              <span>{t("tenon.common.retry")}</span>
            </UnstyledButton>
          </Box>
        )}

        {!playing && !buffering && !errored && (
          <UnstyledButton
            className="w-mv-big-play"
            onClick={(e) => {
              e.stopPropagation()
              togglePlay()
            }}
            aria-label={t("chat.play_video")}
          >
            <IconPlayerPlay size={28} />
          </UnstyledButton>
        )}

        <Box
          className="w-mv-video-controls"
          data-hidden={!chromeVisible && playing ? "" : undefined}
          onClick={(e) => e.stopPropagation()}
        >
          <Box
            ref={barRef}
            className="w-mv-seekbar"
            onPointerDown={handleProgressDown}
            onPointerMove={handleProgressMove}
            onPointerUp={handleProgressUp}
            onPointerCancel={handleProgressUp}
          >
            <Box className="w-mv-seek-track">
              <Box className="w-mv-seek-buffered" style={{ width: `${bufferedPct}%` }} />
              <Box className="w-mv-seek-played" style={{ width: `${progressPct}%` }} />
              <Box className="w-mv-seek-thumb" style={{ insetInlineStart: `${progressPct}%` }} />
            </Box>
          </Box>

          <Group justify="space-between" align="center" gap="xs" wrap="nowrap" mt={4}>
            <Group gap={6} wrap="nowrap">
              <ActionIcon
                size={32}
                radius="xl"
                variant="subtle"
                className="w-mv-icon-btn"
                onClick={togglePlay}
                aria-label={t(playing ? "media.pause" : "chat.play_video")}
              >
                {playing ? <IconPlayerPause size={17} /> : <IconPlayerPlay size={17} />}
              </ActionIcon>
              <Text size="xs" c="white" className="w-mv-time">
                {formatSeconds(currentTime)} / {formatSeconds(duration)}
              </Text>
            </Group>

            <Group gap={4} wrap="nowrap">
              <UnstyledButton className="w-mv-rate-btn" onClick={cycleRate} aria-label={t("media.playback_rate")}>
                {rate}x
              </UnstyledButton>
              <ActionIcon
                size={32}
                radius="xl"
                variant="subtle"
                className="w-mv-icon-btn"
                onClick={toggleMute}
                aria-label={t(muted ? "media.unmute" : "media.mute")}
              >
                {muted ? <IconVolumeOff size={17} /> : <IconVolume size={17} />}
              </ActionIcon>
              <ActionIcon
                size={32}
                radius="xl"
                variant="subtle"
                className="w-mv-icon-btn"
                data-active={rotated || undefined}
                onClick={() => setRotated((r) => !r)}
                aria-label={t("media.rotate")}
              >
                <IconRotateClockwise size={17} />
              </ActionIcon>
            </Group>
          </Group>
        </Box>
      </Box>
    </Box>
  )
}
