import { ActionIcon, Badge, Box, FileButton, Group, Text, Tooltip, UnstyledButton } from "@mantine/core"
import { IconChevronDown, IconChevronUp, IconPaperclip } from "@tabler/icons-react"
import { useNarrow, useT } from "@go-tenon/ui"
import { type ReactNode, type RefObject, useCallback, useEffect, useRef, useState } from "react"
import { flushSync } from "react-dom"
import { MOBILE_COMPOSER_QUERY } from "../layout"

/** MobileComposerState 描述移动端输入框的收起与展开控制状态。 */
export interface MobileComposerState {
  isMobile: boolean // 当前视口是否命中移动端折叠断点
  collapsed: boolean // 当前是否渲染为单行收起底条（桌面端恒为 false）
  containerRef: RefObject<HTMLDivElement | null> // 挂载到 .inbox-composer 根节点，用于识别外部点击自动收起
  expand: () => void // 展开完整输入卡片并在同一事件栈内聚焦文本框
  collapse: () => void // 失焦文本框并收起为单行底条
}

/**
 * useMobileComposer 管理移动端输入框的单行收起与原地展开状态：
 * 打开会话时默认收起释放聊天阅读空间；出现引用回复、更正、采纳 AI 草稿、附件、译文校对或拖拽等上下文时自动展开；
 * 展开后若输入为空且无活跃上下文，点击或滑动消息区外部时自动收回单行条。
 */
export function useMobileComposer({
  textareaRef,
  activeContext,
  canAutoCollapse,
}: {
  textareaRef: RefObject<HTMLTextAreaElement | null>
  activeContext: boolean
  canAutoCollapse: boolean
}): MobileComposerState {
  const isMobile = useNarrow(MOBILE_COMPOSER_QUERY)
  const [expanded, setExpanded] = useState(false)
  const containerRef = useRef<HTMLDivElement>(null)
  const prevActiveRef = useRef(false)

  // 活跃上下文从无到有时自动展开（边沿触发，允许用户后续手动收起查看历史消息）
  useEffect(() => {
    if (activeContext && !prevActiveRef.current) {
      setExpanded(true)
    }
    prevActiveRef.current = activeContext
  }, [activeContext])

  // 空输入且无活跃上下文时，点击输入框及浮层菜单外部自动收回单行条
  useEffect(() => {
    if (!isMobile || !expanded || !canAutoCollapse) return
    const onPointerDown = (e: PointerEvent) => {
      const target = e.target
      if (!(target instanceof Element)) return
      if (containerRef.current?.contains(target)) return
      if (target.closest('[data-portal], [role="menu"], [role="listbox"], [role="dialog"]')) return
      setExpanded(false)
    }
    document.addEventListener("pointerdown", onPointerDown)
    return () => document.removeEventListener("pointerdown", onPointerDown)
  }, [isMobile, expanded, canAutoCollapse])

  const expand = useCallback(() => {
    if (isMobile) {
      // 在点击交互的同步调用栈内挂载并聚焦文本框，确保 iOS Safari 稳定拉起软键盘
      flushSync(() => {
        setExpanded(true)
      })
    }
    const el = textareaRef.current
    if (!el) return
    el.focus()
    const end = el.value.length
    el.setSelectionRange(end, end)
  }, [isMobile, textareaRef])

  const collapse = useCallback(() => {
    textareaRef.current?.blur()
    setExpanded(false)
  }, [textareaRef])

  return {
    isMobile,
    collapsed: isMobile && !expanded,
    containerRef,
    expand,
    collapse,
  }
}

/**
 * MobileComposerBar 是移动端收起态下的单行输入底条：
 * 保留模式底色（普通 / 内部备注 / 工单公开进度）、未发送草稿预览与快捷附件入口，点击任意文字区域原地展开完整卡片。
 */
export function MobileComposerBar({
  placeholder,
  draftText,
  attachmentCount = 0,
  modeIcon,
  tone = "default",
  disabled = false,
  onExpand,
  onAttach,
  attachAccept,
}: {
  placeholder: string
  draftText: string
  attachmentCount?: number
  modeIcon?: ReactNode
  tone?: "default" | "note" | "public"
  disabled?: boolean
  onExpand: () => void
  onAttach?: (files: File[]) => void
  attachAccept?: string
}): ReactNode {
  const t = useT()
  const resetFile = useRef<() => void>(null)
  const trimmed = draftText.trim()
  const hasDraft = Boolean(trimmed) || attachmentCount > 0
  const badgeColor = tone === "note" ? "yellow" : "brand"

  return (
    <Box
      className="inbox-composer-collapsed"
      data-note={tone === "note" || undefined}
      data-public={tone === "public" || undefined}
    >
      <Group gap={4} wrap="nowrap" align="center" className="inbox-composer-collapsed-inner">
        <UnstyledButton
          type="button"
          className="inbox-composer-collapsed-trigger"
          onClick={onExpand}
          aria-label={t("inbox.composer_expand")}
        >
          <Group gap={6} wrap="nowrap" style={{ minWidth: 0 }}>
            {modeIcon}
            {hasDraft && (
              <Badge size="xs" variant="light" color={badgeColor} style={{ flex: "none" }}>
                {t("inbox.composer_draft_badge")}
              </Badge>
            )}
            <Text size="sm" c={trimmed ? undefined : "dimmed"} truncate style={{ flex: 1, minWidth: 0 }}>
              {trimmed || placeholder}
            </Text>
            {attachmentCount > 0 && (
              <Badge size="xs" variant="light" color="gray" style={{ flex: "none" }}>
                {attachmentCount}
              </Badge>
            )}
          </Group>
        </UnstyledButton>

        {onAttach && !disabled && (
          <FileButton
            resetRef={resetFile}
            multiple
            accept={attachAccept}
            onChange={(files) => {
              if (files.length > 0) onAttach(files)
              resetFile.current?.()
            }}
          >
            {(props) => (
              <ActionIcon {...props} variant="subtle" color="gray" size="md" aria-label={t("inbox.attach")}>
                <IconPaperclip size={18} />
              </ActionIcon>
            )}
          </FileButton>
        )}

        <ActionIcon
          variant="subtle"
          color="gray"
          size="md"
          onClick={onExpand}
          aria-label={t("inbox.composer_expand")}
        >
          <IconChevronUp size={18} />
        </ActionIcon>
      </Group>
    </Box>
  )
}

/** MobileComposerCollapseButton 是移动端展开态输入卡片上的收起按钮，点击后回到单行底条释放阅读空间。 */
export function MobileComposerCollapseButton({ onClick }: { onClick: () => void }): ReactNode {
  const t = useT()
  return (
    <Tooltip label={t("inbox.composer_collapse")} openDelay={350}>
      <ActionIcon variant="subtle" color="gray" size="sm" onClick={onClick} aria-label={t("inbox.composer_collapse")}>
        <IconChevronDown size={16} />
      </ActionIcon>
    </Tooltip>
  )
}
