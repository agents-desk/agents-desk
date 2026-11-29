import type {
  ChannelDeleteScope,
  ConversationAutoTranslateRequest,
  ConversationChatDTO,
  ConversationExternalBotCommand,
  ConversationItemDTO,
  ConversationTranslation,
  MemberTenantMember,
} from "@agents-desk/client/tenant"
import {
  ActionIcon,
  Avatar,
  Box,
  Button,
  Center,
  Divider,
  FileButton,
  Group,
  Indicator,
  Loader,
  Menu,
  Paper,
  SegmentedControl,
  Stack,
  Text,
  Textarea,
  ThemeIcon,
  Tooltip,
} from "@mantine/core"
import { useOs } from "@mantine/hooks"
import { notifications } from "@mantine/notifications"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import {
  IconArrowUpLeft,
  IconCheckbox,
  IconLanguage,
  IconLayoutSidebarRight,
  IconLock,
  IconPaperclip,
  IconPencil,
  IconSlash,
  IconTrash,
  IconUsersGroup,
  IconX,
} from "@tabler/icons-react"
import {
  AsidePane,
  EmptyState,
  ImageLightbox,
  InspectorSkeleton,
  notifyError,
  notifySuccess,
  PaneHeader,
  TriggerMenu,
  textTriggerRule,
  useAsidePaneState,
  useLanguage,
  useNarrow,
  useT,
  useTextTrigger,
  useTimeZone,
  useUploadQueue,
} from "@go-tenon/ui"
import { Fragment, type ReactNode, useCallback, useEffect, useMemo, useRef, useState } from "react"
import { kit, tenantApi } from "../api"
import { ContactAvatar } from "../contacts/display"
import {
  ATTACHMENT_ACCEPT,
  AttachmentStrip,
  type LightboxImage,
  toAttachmentInput,
  type UploadedMedia,
  uploadMediaFile,
  useAttachmentLimits,
} from "../inbox/Attachments"
import { useConversationChannel } from "../inbox/channel"
import { channelColor, ChannelChip } from "../inbox/channel-badge"
import {
  ComposerSendArea,
  InlineTranslationPane,
  resolveInternalTargetLanguage,
  useComposerTranslation,
  verifiedTranslationOf,
} from "../inbox/ComposerTranslation"
import { prependTimelineItems, useMe, useMembers, useTeams, useTimeline } from "../inbox/data"
import { describeEvent } from "../inbox/events"
import { type FillWatcher, useFillVisible } from "../inbox/fill"
import { clock, dayLabel, fullDateTime, sameDay } from "../inbox/format"
import {
  ActorAvatar,
  canGroupItems,
  DeleteMessagesModal,
  DeliveryStatus,
  isExternalActor,
  MessageBubble,
  TimelineNote,
  TranslationCaption,
  translationOf,
  TypingIndicator,
  useSyncRead,
} from "../inbox/MessagePrimitives"
import { MuteButton } from "../inbox/MuteButton"
import { languageName, sameLanguage } from "../languages"
import { isTypingTarget, NARROW_QUERY } from "../layout"
import { BusinessDetails } from "./BusinessDetails"
import {
  botCommandKey,
  formatBotCommand,
  hasMultipleBots,
  isLeadingSlashTrigger,
  isSlashCommand,
  matchBotCommands,
} from "./bot-commands"
import { chatDisplayName, useChat } from "./data"
import { GroupDetails } from "./GroupDetails"
import { PeerDetails } from "./PeerDetails"
import { firstUnread, NewMessagesDivider, ScrollToBottomButton, useStickToBottom } from "../inbox/stick-to-bottom"
import { clearDraft, type DraftMode, getDraft, saveDraft } from "../inbox/drafts"
import { MobileComposerBar, MobileComposerCollapseButton, useMobileComposer } from "../inbox/MobileComposerBar"
import { ConversationSkeleton, TimelineSkeleton } from "../components/detail-skeleton"

/**
 * ChatView 是单条聊天（内部单聊/群聊 或 商务沟通 1:1/外部群聊）的主对话区：
 * 顶栏展示对方资料/渠道徽章/群成员数与右侧详情栏开关；
 * 中间消息流支持连续消息分组、跨语言自动互译（按阅读者语言默认展示译文并支持单条切换原文）、商务沟通内部备注、外部渠道送达状态与重发、附件灯箱、@高亮和正在输入提示；
 * 底部输入框支持商务沟通“回复 / 内部备注”切换、@ 提及、拖拽/粘贴附件、统一译文校对展开栏及快捷键发送。
 */
export function ChatView({
  id,
  tenantId,
  back,
  onOpenChat,
}: {
  id: string
  tenantId: string
  back: () => void
  onOpenChat: (chatId: string) => void
}): ReactNode {
  const t = useT()
  const ui = useLanguage()
  const narrow = useNarrow(NARROW_QUERY)
  const queryClient = useQueryClient()
  const me = useMe()
  const chatQuery = useChat(id)
  const timeline = useTimeline(id)
  const translation = useQuery(kit.queries.translation.settings())
  const translating = translation.data?.enabled ?? false
  const { typing, notifyTyping, clearTyping } = useConversationChannel(tenantId, id, me.data?.id)

  const details = useAsidePaneState("chat-details", { compactQuery: NARROW_QUERY })
  const [editingItem, setEditingItem] = useState<ConversationItemDTO | null>(null)

  const toggleAutoTranslate = useMutation({
    mutationFn: (enabled: boolean) => tenantApi.chat.autoTranslate(id, { auto_translate: enabled }),
    onSuccess: (updated) => {
      queryClient.setQueryData(kit.queries.chat.get(id).queryKey, updated)
      void queryClient.invalidateQueries({ queryKey: kit.queries.chat.key() })
      notifySuccess(t(updated.auto_translate ? "chat.auto_translate_enabled" : "chat.auto_translate_disabled"))
    },
    onError: (err) => notifyError(err),
  })

  useEffect(() => {
    setEditingItem(null)
  }, [id])

  const chat = chatQuery.data
  const canLoadBotCommands = Boolean(
    chat && chat.scope === "external" && chat.mode === "group" && chat.channel?.kind === "telegram_account",
  )
  const botCommandsQuery = useQuery({
    ...kit.queries.chat.botCommands(id),
    enabled: canLoadBotCommands,
    staleTime: 5 * 60_000,
    retry: false,
  })
  const botCommands = useMemo(() => {
    const raw = botCommandsQuery.data ?? []
    const seen = new Set<string>()
    const unique: ConversationExternalBotCommand[] = []
    for (const item of raw) {
      const k = botCommandKey(item)
      if (seen.has(k)) continue
      seen.add(k)
      unique.push(item)
    }
    return unique
  }, [botCommandsQuery.data])

  const sendBotCommand = useMutation({
    mutationFn: (command: string) => tenantApi.chat.messageSend(id, { text: command }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: kit.queries.chat.key() })
      void queryClient.invalidateQueries({ queryKey: [...kit.queries.conversation.key(), "timeline", id] })
    },
    onError: (err) => notifyError(err),
  })
  const handleSendBotCommand = useCallback(
    (command: string) => {
      if (sendBotCommand.isPending) return
      const trimmed = command.trim()
      if (!trimmed) return
      sendBotCommand.mutate(trimmed)
    },
    [sendBotCommand],
  )
  // 打开时读到的位置：“新消息”分隔线画在它之后，读过之后也保持在原处
  const readAtOpen = useRef<number | null>(null)
  if (chat && readAtOpen.current === null) readAtOpen.current = chat.read_seq
  const last = timeline.data?.at(-1)
  useEffect(() => {
    if (last?.kind === "message" || last?.kind === "note") {
      clearTyping(isExternalActor(last.actor.type) ? "contact" : last.actor.id)
    }
  }, [last, clearTyping])

  // 页面在前台且出现更新的消息时推进已读位置，从后台切回前台时同步补标已读
  useSyncRead({
    ready: Boolean(chat),
    readSeq: chat?.read_seq ?? 0,
    lastSeq: last?.seq ?? 0,
    onMark: (seq) => {
      void tenantApi.conversation.read(id, { seq }).then(() => {
        void queryClient.invalidateQueries({ queryKey: kit.queries.chat.key() })
        void queryClient.invalidateQueries({ queryKey: kit.queries.conversation.inbox().queryKey })
      })
    },
  })

  // 聊天的快捷键（非输入态生效）：I 切换详情栏；R、N 由输入框处理
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.metaKey || e.ctrlKey || e.altKey || e.shiftKey || isTypingTarget(e.target)) return
      if (e.key.toLowerCase() === "i") {
        e.preventDefault()
        details.toggle()
      }
    }
    window.addEventListener("keydown", onKeyDown)
    return () => window.removeEventListener("keydown", onKeyDown)
  }, [details.toggle])

  // 还没有数据（直接打开链接或网络较慢）时显示与页面同样布局的骨架，详情栏保持原来的开合，数据到达后只替换内容
  if (!chat) {
    if (chatQuery.isError) {
      return (
        <Box style={{ flex: 1, minWidth: 0, display: "flex", flexDirection: "column" }}>
          {narrow && <PaneHeader back={back} />}
          <EmptyState fill title={t("chat.not_found")} />
        </Box>
      )
    }
    return (
      <Group gap={0} h="100%" wrap="nowrap" align="stretch" style={{ flex: 1, minWidth: 0 }}>
        <ConversationSkeleton back={narrow ? back : undefined} />
        <AsidePane
          opened={details.opened}
          onClose={details.close}
          compactQuery={NARROW_QUERY}
          resizable={{ storageKey: "chat-details", defaultWidth: 320, min: 260, max: 420 }}
        >
          <InspectorSkeleton onClose={details.close} closeLabel={t("inbox.close_details")} />
        </AsidePane>
      </Group>
    )
  }

  const isExternal = chat.scope === "external"
  const isTelegramAccount = chat.channel?.kind === "telegram_account"
  const title = chatDisplayName(chat, t)
  const chColor = chat.channel ? channelColor(chat.channel.kind) : "brand"

  let subtitle: string
  if (isExternal) {
    const langLabel = chat.language ? languageName(chat.language, ui) : ""
    if (chat.mode === "group") {
      subtitle = [t("chat.members_count", { n: chat.participant_count }), langLabel].filter(Boolean).join(" · ")
    } else {
      subtitle = [chat.contact?.email, langLabel].filter(Boolean).join(" · ") || chat.channel?.name || ""
    }
  } else {
    subtitle =
      chat.mode === "group"
        ? t("chat.members_count", { n: chat.participant_count })
        : chat.peer?.status === "online"
          ? t("chat.status_online")
          : t("chat.status_away")
  }

  const detailsLabel = t(
    isExternal
      ? chat.mode === "group"
        ? "chat.business_group_details"
        : "chat.business_contact_details"
      : chat.mode === "group"
        ? "chat.group_settings"
        : "chat.peer_details",
  )

  return (
    <Group gap={0} h="100%" wrap="nowrap" align="stretch" style={{ flex: 1, minWidth: 0 }}>
      <Box style={{ flex: 1, minWidth: 0, display: "flex", flexDirection: "column", height: "100%" }}>
        <PaneHeader fixed={!narrow} back={narrow ? back : undefined}>
          <Group gap="sm" wrap="nowrap" style={{ flex: 1, minWidth: 0 }}>
            {chat.mode === "group" ? (
              <ThemeIcon size={32} radius="xl" variant="light" color={isExternal ? chColor : "brand"} style={{ flex: "none" }}>
                <IconUsersGroup size={16} stroke={1.6} />
              </ThemeIcon>
            ) : isExternal ? (
              <ContactAvatar contact={chat.contact} size={32} />
            ) : (
              <Indicator
                size={8}
                offset={2}
                position="bottom-end"
                color={chat.peer?.status === "online" ? "green" : "gray"}
                withBorder
                style={{ flex: "none" }}
              >
                <Avatar size={32} radius="xl" name={title} color="initials" src={chat.peer?.avatar_url || undefined} />
              </Indicator>
            )}
            <Box style={{ minWidth: 0, flex: 1 }}>
              <Group gap={6} wrap="nowrap" style={{ minWidth: 0 }}>
                <Text size="md" fw={600} truncate lh={1.25}>
                  {title}
                </Text>
                {isExternal && chat.channel && <ChannelChip channel={chat.channel} />}
              </Group>
              {subtitle && (
                <Text size="xs" c="dimmed" truncate lh={1.25}>
                  {subtitle}
                </Text>
              )}
            </Box>
          </Group>

          <Group gap={6} wrap="nowrap" style={{ flex: "none" }} data-tn-density="dense">
            {isTelegramAccount && translating && (
              <Tooltip label={t(chat.auto_translate ? "chat.auto_translate_on" : "chat.auto_translate_off")}>
                <ActionIcon
                  variant={chat.auto_translate ? "light" : "subtle"}
                  color={chat.auto_translate ? "bright-blue" : "gray"}
                  size="input-sm"
                  loading={toggleAutoTranslate.isPending}
                  aria-label={t(chat.auto_translate ? "chat.auto_translate_on" : "chat.auto_translate_off")}
                  onClick={() => toggleAutoTranslate.mutate(!chat.auto_translate)}
                >
                  <IconLanguage size={16} />
                </ActionIcon>
              </Tooltip>
            )}
            <MuteButton id={chat.id} muted={chat.muted} />
            <Tooltip label={detailsLabel}>
              <ActionIcon
                variant={details.opened ? "light" : "subtle"}
                color={details.opened ? undefined : "gray"}
                size="input-sm"
                aria-label={detailsLabel}
                onClick={details.toggle}
              >
                <IconLayoutSidebarRight size={16} />
              </ActionIcon>
            </Tooltip>
          </Group>
        </PaneHeader>

        <ChatTimeline
          chat={chat}
          readSeq={readAtOpen.current ?? 0}
          typingNames={typing.map((x) => (x.contact ? title : (x.name ?? ""))).filter(Boolean)}
          onEdit={setEditingItem}
          onCommandClick={canLoadBotCommands ? handleSendBotCommand : undefined}
        />

        <ChatComposer
          key={chat.id}
          chat={chat}
          editing={editingItem}
          onClearEditing={() => setEditingItem(null)}
          botCommands={botCommands}
          onSendCommand={canLoadBotCommands ? handleSendBotCommand : undefined}
          sendingCommand={sendBotCommand.isPending}
          onTyping={notifyTyping}
        />
      </Box>

      <AsidePane
        opened={details.opened}
        onClose={details.close}
        compactQuery={NARROW_QUERY}
        resizable={{ storageKey: "chat-details", defaultWidth: 320, min: 260, max: 420 }}
      >
        {isExternal ? (
          <BusinessDetails chat={chat} onClose={details.close} onLeft={back} />
        ) : chat.mode === "group" ? (
          <GroupDetails chat={chat} onClose={details.close} onLeft={back} />
        ) : (
          <PeerDetails chat={chat} onClose={details.close} onOpenChat={onOpenChat} />
        )}
      </AsidePane>
    </Group>
  )
}

/** ChatTimeline 渲染聊天的消息流，支持按天分组、3 分钟同人连续消息合并、内部备注、跨语言译文与单条原文切换、送达状态、附件灯箱与正在输入提示。 */
function ChatTimeline({
  chat,
  readSeq,
  typingNames,
  onEdit,
  onCommandClick,
}: {
  chat: ConversationChatDTO
  readSeq: number
  typingNames: string[]
  onEdit: (item: ConversationItemDTO) => void
  onCommandClick?: (command: string) => void
}): ReactNode {
  const t = useT()
  const ui = useLanguage()
  const zone = useTimeZone()
  const queryClient = useQueryClient()
  const me = useMe()
  const { byId } = useMembers()
  const teams = useTeams()
  const items = useTimeline(chat.id)
  const translation = useQuery(kit.queries.translation.settings())
  const translating = translation.data?.enabled ?? false
  const isTelegramAccount = chat.channel?.kind === "telegram_account"
  const autoTranslating = translating && (!isTelegramAccount || chat.auto_translate)
  const watch = useFillVisible(autoTranslating, me.data?.language)
  const [lightbox, setLightbox] = useState<LightboxImage | null>(null)
  const [selectedIds, setSelectedIds] = useState<string[]>([])
  const [deleteTarget, setDeleteTarget] = useState<{ ids: string[]; modes: ChannelDeleteScope[] } | null>(null)
  const [loadingOlder, setLoadingOlder] = useState(false)
  const [localExhausted, setLocalExhausted] = useState(false)
  const [remoteExhausted, setRemoteExhausted] = useState(!isTelegramAccount || chat.history_exhausted)
  const loadingOlderRef = useRef(false)

  useEffect(() => {
    setSelectedIds([])
    setDeleteTarget(null)
  }, [chat.id])

  const deleteMutation = useMutation({
    mutationFn: ({ ids, scope }: { ids: string[]; scope: ChannelDeleteScope }) =>
      tenantApi.conversation.itemsDelete(chat.id, { item_ids: ids, scope }),
    onSuccess: () => {
      setDeleteTarget(null)
      setSelectedIds([])
      void queryClient.invalidateQueries({ queryKey: kit.queries.chat.key() })
      void queryClient.invalidateQueries({ queryKey: [...kit.queries.conversation.key(), "timeline", chat.id] })
    },
    onError: (err) => notifyError(err),
  })
  const initialFetchedRef = useRef<Set<string>>(new Set())
  const list = items.data ?? []
  const isExternal = chat.scope === "external"
  const stick = useStickToBottom({ ready: !items.isPending, list, myId: me.data?.id, typingCount: typingNames.length })

  useEffect(() => {
    setLocalExhausted(false)
    setRemoteExhausted(!isTelegramAccount || chat.history_exhausted)
    loadingOlderRef.current = false
    setLoadingOlder(false)
  }, [chat.id, isTelegramAccount])

  useEffect(() => {
    if (chat.history_exhausted) setRemoteExhausted(true)
  }, [chat.history_exhausted])

  const loadOlder = useCallback(async () => {
    if (loadingOlderRef.current) return
    if (localExhausted && remoteExhausted) return
    loadingOlderRef.current = true
    setLoadingOlder(true)
    const scroller = stick.scroller.current
    const prevHeight = scroller?.scrollHeight ?? 0
    const prevTop = scroller?.scrollTop ?? 0
    const restoreScroll = () => {
      if (!scroller) return
      requestAnimationFrame(() => {
        const delta = scroller.scrollHeight - prevHeight
        if (delta > 0) scroller.scrollTop = prevTop + delta
      })
    }
    try {
      if (!localExhausted && list.length > 0) {
        const oldestSeq = list[0].seq
        const localPage = await tenantApi.conversation.items(chat.id, { before: String(oldestSeq), limit: 50 })
        if (localPage.length > 0) {
          prependTimelineItems(queryClient, chat.id, localPage)
          if (localPage.length < 50) setLocalExhausted(true)
          restoreScroll()
          return
        }
        setLocalExhausted(true)
      }
      if (isTelegramAccount && !remoteExhausted) {
        const res = await tenantApi.chat.historyLoad(chat.id, { limit: 30 })
        if (res.items.length > 0) {
          prependTimelineItems(queryClient, chat.id, res.items)
          restoreScroll()
        }
        if (res.exhausted) {
          setRemoteExhausted(true)
          void queryClient.invalidateQueries({ queryKey: kit.queries.chat.get(chat.id).queryKey })
        }
      }
    } catch (err) {
      notifyError(err)
    } finally {
      loadingOlderRef.current = false
      setLoadingOlder(false)
    }
  }, [chat.id, isTelegramAccount, list, localExhausted, queryClient, remoteExhausted, stick.scroller])

  // 打开 Telegram 个人号聊天且本地仅有同步预览（<= 1 条）时，自动拉取最近一页历史消息
  useEffect(() => {
    if (!isTelegramAccount || items.isPending || chat.history_exhausted) return
    if (list.length > 1 || initialFetchedRef.current.has(chat.id)) return
    initialFetchedRef.current.add(chat.id)
    void loadOlder()
  }, [chat.history_exhausted, chat.id, isTelegramAccount, items.isPending, list.length, loadOlder])

  const handleScroll = useCallback(() => {
    stick.onScroll()
    const el = stick.scroller.current
    if (!el || loadingOlderRef.current || (localExhausted && remoteExhausted)) return
    if (el.scrollTop <= 80 && list.length > 0) {
      void loadOlder()
    }
  }, [list.length, loadOlder, localExhausted, remoteExhausted, stick])

  const names = {
    member: (id: string) => (id === me.data?.id ? t("inbox.you") : (byId.get(id)?.name ?? t("event.someone"))),
    team: (id: string) => teams.find((x) => x.id === id)?.name ?? "",
  }

  const authorOf = (it: ConversationItemDTO): string => {
    if (it.actor.type === "contact") {
      return it.actor.name || chat.contact?.name || t("inbox.visitor")
    }
    if (it.actor.type === "external_user") {
      return it.actor.name || it.actor.external_id || t("inbox.visitor")
    }
    if (it.actor.type === "member") {
      return names.member(it.actor.id)
    }
    if (it.actor.type === "bot") {
      return it.actor.name || t("event.system")
    }
    return t("event.system")
  }

  if (items.isPending) {
    return (
      <Box className="inbox-timeline" px="var(--tn-pane-px)" py="md">
        <TimelineSkeleton />
      </Box>
    )
  }

  const firstNew = firstUnread(list, readSeq, me.data?.id)
  const byItemId = new Map(list.map((item) => [item.id, item]))
  const selecting = selectedIds.length > 0
  const toggleSelect = (itemId: string) => {
    setSelectedIds((prev) => (prev.includes(itemId) ? prev.filter((id) => id !== itemId) : [...prev, itemId]))
  }
  const openBatchDelete = () => {
    const selectedItems = list.filter((it) => selectedIds.includes(it.id) && it.can_delete)
    if (selectedItems.length === 0) return
    const lists: ChannelDeleteScope[][] = selectedItems.map((it) => it.delete_modes ?? ["everyone"])
    const common = lists[0].filter((mode) => lists.every((l) => l.includes(mode)))
    setDeleteTarget({ ids: selectedItems.map((it) => it.id), modes: common.length > 0 ? common : ["everyone"] })
  }
  const bothMessages = (a: ConversationItemDTO, b: ConversationItemDTO) => a.kind === "message" && b.kind === "message"
  const memberOf = (memberId: string) =>
    byId.get(memberId) ??
    (memberId === me.data?.id ? me.data : undefined) ??
    chat.participants?.find((p) => p.type === "member" && p.id === memberId)

  return (
    <Box className="inbox-timeline-wrap">
      {selecting && (
        <Paper
          px="var(--tn-pane-px)"
          py={6}
          radius={0}
          style={{ borderBottom: "1px solid var(--tn-border)", background: "var(--tn-surface)" }}
        >
          <Group justify="space-between" gap="xs">
            <Text size="xs" fw={600}>
              {t("inbox.message_selected_count", { n: selectedIds.length })}
            </Text>
            <Group gap="xs">
              <Button size="compact-xs" color="red" leftSection={<IconTrash size={13} />} onClick={openBatchDelete}>
                {t("inbox.message_delete")}
              </Button>
              <ActionIcon size="sm" variant="subtle" color="gray" onClick={() => setSelectedIds([])} aria-label={t("inbox.cancel")}>
                <IconX size={14} />
              </ActionIcon>
            </Group>
          </Group>
        </Paper>
      )}
      <Box ref={stick.scroller} className="inbox-timeline" onScroll={handleScroll}>
        <Stack gap={0} px="var(--tn-pane-px)" py="md">
          {loadingOlder ? (
            <Center py="xs">
              <Group gap="xs">
                <Loader size={12} />
                <Text size="xs" c="dimmed">
                  {t("chat.loading_history")}
                </Text>
              </Group>
            </Center>
          ) : isTelegramAccount && list.length > 0 && localExhausted && remoteExhausted ? (
            <Center py="xs">
              <Text size="xs" c="dimmed">
                {t("chat.history_exhausted")}
              </Text>
            </Center>
          ) : isTelegramAccount && list.length > 0 && !(localExhausted && remoteExhausted) ? (
            <Center pb="xs">
              <Button size="compact-xs" variant="subtle" color="gray" onClick={() => void loadOlder()}>
                {t("chat.load_older_history")}
              </Button>
            </Center>
          ) : null}
          {list.length === 0 && !loadingOlder && (
            <Center py="xl">
              <Text size="sm" c="dimmed">
                {t("chat.start_hint")}
              </Text>
            </Center>
          )}
          {list.map((it, i) => {
            const prev = list[i - 1]
            const next = list[i + 1]
            const showDay = i === 0 || !sameDay(prev.created_at, it.created_at, zone)
            const showNew = it === firstNew
            const groupedWithPrev = !showDay && !showNew && canGroupItems(prev, it, firstNew, bothMessages, zone)
            const groupedWithNext = Boolean(next) && canGroupItems(it, next, firstNew, bothMessages, zone)
            const gapTop = i === 0 ? 0 : groupedWithPrev ? 4 : 16
            const isOwn = it.actor.type === "member" && it.actor.id === me.data?.id
            const mine = isExternal ? !isExternalActor(it.actor.type) : isOwn
            const author = authorOf(it)
            const quotedItem = it.reply_to_item_id ? byItemId.get(it.reply_to_item_id) : undefined
            const quote = quotedItem
              ? {
                  author: authorOf(quotedItem),
                  text: quotedItem.content.text || quotedItem.content.original || "…",
                }
              : it.reply_to_deleted
                ? { author: "", text: t("inbox.message_deleted_quote") }
                : undefined
            return (
              <Fragment key={it.id}>
                {showDay && <Divider my={i === 0 ? 4 : 12} label={dayLabel(it.created_at, ui, t, zone)} labelPosition="center" />}
                {showNew && <NewMessagesDivider />}
                {it.kind === "event" ? (
                  <Text size="xs" c="dimmed" ta="center" mt={gapTop} className="inbox-event">
                    {describeEvent(it, byId, names, t, ui, zone)} · {clock(it.created_at, ui, zone)}
                  </Text>
                ) : it.kind === "note" ? (
                  <TimelineNote
                    conversationId={chat.id}
                    it={it}
                    author={author}
                    avatar={<ActorAvatar actor={it.actor} size={18} member={memberOf(it.actor.id)} fallbackName={author} />}
                    isOwn={isOwn}
                    time={clock(it.created_at, ui, zone)}
                    fullTime={fullDateTime(it.created_at, ui, zone)}
                    lang={me.data?.language}
                    translating={autoTranslating}
                    watch={watch}
                    mt={gapTop}
                    onPreview={setLightbox}
                  />
                ) : (
                  <ChatBubble
                    chat={chat}
                    it={it}
                    mine={mine}
                    isOwn={isOwn}
                    author={author}
                    avatar={
                      <ActorAvatar
                        actor={it.actor}
                        size={32}
                        member={it.actor.type === "member" ? memberOf(it.actor.id) : undefined}
                        contact={chat.contact}
                        fallbackName={author}
                      />
                    }
                    time={clock(it.created_at, ui, zone)}
                    fullTime={fullDateTime(it.created_at, ui, zone)}
                    editedTime={it.edited_at ? fullDateTime(it.edited_at, ui, zone) : undefined}
                    first={!groupedWithPrev}
                    last={!groupedWithNext}
                    lang={me.data?.language}
                    translating={translating}
                    autoTranslating={autoTranslating}
                    watch={watch}
                    mt={gapTop}
                    quote={quote}
                    selecting={selecting}
                    selected={selectedIds.includes(it.id)}
                    onToggleSelect={it.can_delete ? () => toggleSelect(it.id) : undefined}
                    onEdit={onEdit}
                    onDelete={
                      it.can_delete
                        ? () => setDeleteTarget({ ids: [it.id], modes: it.delete_modes ?? ["everyone"] })
                        : undefined
                    }
                    onCommandClick={!selecting ? onCommandClick : undefined}
                    onPreview={setLightbox}
                  />
                )}
              </Fragment>
            )
          })}
          <TypingIndicator names={typingNames} />
        </Stack>
      </Box>
      <ScrollToBottomButton stick={stick} />
      <ImageLightbox src={lightbox?.src ?? null} filename={lightbox?.filename} onClose={() => setLightbox(null)} />
      <DeleteMessagesModal
        opened={Boolean(deleteTarget)}
        count={deleteTarget?.ids.length ?? 0}
        modes={deleteTarget?.modes ?? ["everyone"]}
        loading={deleteMutation.isPending}
        onClose={() => setDeleteTarget(null)}
        onConfirm={(scope) => {
          if (deleteTarget) deleteMutation.mutate({ ids: deleteTarget.ids, scope })
        }}
      />
    </Box>
  )
}

/** ChatBubble 渲染聊天中的单条气泡消息，自动展示跨语言译文并支持单条切换原文、发送译文展开、原地编辑与删除以及外部渠道送达状态与失败重发。 */
function ChatBubble({
  chat,
  it,
  mine,
  isOwn,
  author,
  avatar,
  time,
  fullTime,
  editedTime,
  first,
  last,
  lang,
  translating,
  autoTranslating,
  watch,
  mt,
  quote,
  selecting,
  selected,
  onToggleSelect,
  onEdit,
  onDelete,
  onCommandClick,
  onPreview,
}: {
  chat: ConversationChatDTO
  it: ConversationItemDTO
  mine: boolean
  isOwn: boolean
  author: string
  avatar: ReactNode
  time: string
  fullTime: string
  editedTime?: string
  first: boolean
  last: boolean
  lang: string | undefined
  translating: boolean
  autoTranslating: boolean
  watch: FillWatcher
  mt: number
  quote?: { author: string; text: string }
  selecting?: boolean
  selected?: boolean
  onToggleSelect?: () => void
  onEdit: (item: ConversationItemDTO) => void
  onDelete?: () => void
  onCommandClick?: (command: string) => void
  onPreview: (img: LightboxImage) => void
}): ReactNode {
  const t = useT()
  const queryClient = useQueryClient()
  const [showOriginal, setShowOriginal] = useState(false)
  const [showSentTranslation, setShowSentTranslation] = useState(false)
  const [showVerified, setShowVerified] = useState(false)
  const [manualPending, setManualPending] = useState(false)

  const manualTranslate = useMutation({
    mutationFn: () => tenantApi.translation.fill({ item_ids: [it.id] }),
    onMutate: () => setManualPending(true),
    onError: (err) => {
      setManualPending(false)
      notifyError(err)
    },
  })

  const retry = useMutation({
    mutationFn: ({ skipTranslation }: { skipTranslation?: boolean } = {}) =>
      tenantApi.conversation.retry(chat.id, it.id, skipTranslation ? { skip_translation: true } : {}),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: kit.queries.chat.key() })
      void queryClient.invalidateQueries({ queryKey: [...kit.queries.conversation.key(), "timeline", chat.id] })
    },
    onError: (err) => notifyError(err),
  })

  const isExternal = chat.scope === "external"
  const raw = it.content.text ?? ""
  const translatableForViewer = isExternalActor(it.actor.type) || (it.actor.type === "member" && !isOwn)
  const translated = translatableForViewer ? translationOf(it, lang) : undefined
  const sentAs = isExternal && mine && it.content.original ? it.content.language : undefined
  const verified = !sentAs && isOwn ? verifiedTranslationOf(it) : undefined
  const shown = translated && !showOriginal ? translated : sentAs ? (it.content.original ?? "") : raw
  const fromLang = it.derived.language as string | undefined
  const sameAsViewer = Boolean(fromLang && lang && sameLanguage(fromLang, lang))
  const needFill = translatableForViewer && autoTranslating && it.untranslated
  const canManualTranslate =
    translatableForViewer && translating && !autoTranslating && !translated && !sameAsViewer && Boolean(raw.trim())

  useEffect(() => {
    if (manualPending && (Boolean(translated) || sameAsViewer)) {
      setManualPending(false)
    }
  }, [manualPending, sameAsViewer, translated])

  const hasCaption = Boolean(translated || needFill || manualPending || canManualTranslate || sentAs || verified)
  const caption = hasCaption ? (
    <TranslationCaption
      translated={translated}
      needFill={needFill}
      fromLang={fromLang}
      showOriginal={showOriginal}
      onToggleOriginal={() => setShowOriginal((v) => !v)}
      sentAs={sentAs}
      showSent={showSentTranslation}
      onToggleSent={() => setShowSentTranslation((v) => !v)}
      verifiedLang={verified?.language}
      showVerified={showVerified}
      onToggleVerified={() => setShowVerified((v) => !v)}
      canManualTranslate={canManualTranslate}
      manualTranslating={manualPending}
      onManualTranslate={() => manualTranslate.mutate()}
    />
  ) : undefined

  const showDelivery = Boolean(isExternal && mine && it.delivery && (last || it.delivery === "failed" || it.delivery === "sending"))
  const deliveryNode = showDelivery ? (
    <DeliveryStatus item={it} retrying={retry.isPending} onRetry={(opts) => retry.mutate(opts)} />
  ) : undefined

  const expandedTranslation =
    sentAs && showSentTranslation ? { language: sentAs, text: raw } : verified && showVerified ? verified : undefined

  const canEdit = Boolean(it.can_edit)
  const canDelete = Boolean(it.can_delete && onDelete)

  return (
    <MessageBubble
      conversationId={chat.id}
      itemId={it.id}
      attachments={it.attachments}
      seq={it.seq}
      watchRef={needFill ? watch(it.id) : undefined}
      mine={mine}
      first={first}
      last={last}
      mt={mt}
      author={author}
      avatar={avatar}
      time={time}
      fullTime={fullTime}
      text={shown || undefined}
      mentions
      quote={quote}
      original={Boolean(translated && showOriginal)}
      expandedTranslation={expandedTranslation}
      caption={caption}
      footerExtra={deliveryNode}
      contextMenuActions={{
        onEdit: canEdit ? () => onEdit(it) : undefined,
        onDelete: canDelete ? onDelete : undefined,
        onToggleSelect: canDelete ? onToggleSelect : undefined,
        onToggleOriginal: translated ? () => setShowOriginal((v) => !v) : undefined,
        showOriginal,
        onManualTranslate: canManualTranslate ? () => manualTranslate.mutate() : undefined,
      }}
      edited={Boolean(it.revision)}
      editedTime={editedTime}
      selecting={selecting}
      selected={selected}
      onToggleSelect={onToggleSelect}
      extraActions={
        canEdit || canDelete ? (
          <Group gap={2} wrap="nowrap">
            {canEdit && (
              <Tooltip label={t("inbox.message_edit")}>
                <ActionIcon
                  size="xs"
                  variant="subtle"
                  color="gray"
                  aria-label={t("inbox.message_edit")}
                  onClick={() => onEdit(it)}
                >
                  <IconPencil size={12} />
                </ActionIcon>
              </Tooltip>
            )}
            {canDelete && onDelete && (
              <>
                <Tooltip label={t("inbox.message_delete")}>
                  <ActionIcon
                    size="xs"
                    variant="subtle"
                    color="gray"
                    aria-label={t("inbox.message_delete")}
                    onClick={onDelete}
                  >
                    <IconTrash size={12} />
                  </ActionIcon>
                </Tooltip>
                {onToggleSelect && (
                  <Tooltip label={t("inbox.message_select")}>
                    <ActionIcon
                      size="xs"
                      variant="subtle"
                      color="gray"
                      aria-label={t("inbox.message_select")}
                      onClick={onToggleSelect}
                    >
                      <IconCheckbox size={12} />
                    </ActionIcon>
                  </Tooltip>
                )}
              </>
            )}
          </Group>
        ) : undefined
      }
      onCommandClick={onCommandClick}
      onPreview={onPreview}
    />
  )
}

/** ChatComposer 是聊天底部的统一输入卡片：商务沟通支持“回复 / 内部备注”切换、Telegram 风格底部编辑条、群机器人斜杠命令菜单与对外自动翻译，支持 @ 提及、拖拽/粘贴附件、译文校对及快捷键发送。 */
function ChatComposer({
  chat,
  editing,
  onClearEditing,
  botCommands,
  onSendCommand,
  sendingCommand,
  onTyping,
}: {
  chat: ConversationChatDTO
  editing?: ConversationItemDTO | null
  onClearEditing?: () => void
  botCommands: ConversationExternalBotCommand[]
  onSendCommand?: (command: string) => void
  sendingCommand?: boolean
  onTyping: () => void
}): ReactNode {
  const t = useT()
  const ui = useLanguage()
  const os = useOs()
  const isMac = os === "macos" || os === "ios"
  const modeKey = isMac ? "⌘I" : "Ctrl+I"
  const sendModKey = isMac ? "⌘ + ↵" : "Ctrl + Enter"
  const queryClient = useQueryClient()
  const me = useMe()
  const ctrlEnterSend = me.data?.send_shortcut === "ctrl_enter"
  const { list: allMembers, byId: membersById } = useMembers()

  const isExternal = chat.scope === "external"
  // 未发送的内容按聊天保存为草稿（与收件箱共用），切换聊天再回来不丢失
  const [replyMode, setReplyMode] = useState<DraftMode>(() => (isExternal ? (getDraft(chat.id)?.mode ?? "reply") : "reply"))
  const note = isExternal && replyMode === "note"

  const [text, setText] = useState(() => getDraft(chat.id)?.text ?? "")
  const [mentionIds, setMentionIds] = useState<string[]>(() => getDraft(chat.id)?.mentionIds ?? [])
  const [dragging, setDragging] = useState(false)
  const dragDepth = useRef(0)
  const area = useRef<HTMLTextAreaElement>(null)
  const resetFile = useRef<() => void>(null)

  useEffect(() => {
    saveDraft(chat.id, { text, mode: replyMode, mentionIds })
  }, [chat.id, text, replyMode, mentionIds])

  // 选定编辑目标时切回回复模式、聚焦输入框，并带入原消息正文（有译文原文时带入原文）
  const prevEditingRef = useRef<string | null>(null)
  useEffect(() => {
    const nextId = editing?.id ?? null
    if (nextId && nextId !== prevEditingRef.current) {
      setReplyMode("reply")
      setText(editing?.content.original || editing?.content.text || "")
      requestAnimationFrame(() => {
        const el = area.current
        if (!el) return
        el.focus()
        const end = el.value.length
        el.setSelectionRange(end, end)
      })
    }
    prevEditingRef.current = nextId
  }, [editing])

  const attachmentLimits = useAttachmentLimits()
  const queue = useUploadQueue<UploadedMedia>({
    upload: (file) => uploadMediaFile(file, (f) => tenantApi.file.upload({ file: f })),
    accept: ATTACHMENT_ACCEPT,
    maxFiles: attachmentLimits.maxFiles,
    maxSize: attachmentLimits.maxSize,
    onError: (message) => notifications.show({ color: "red", message }),
  })
  const attachmentInputs = queue.ready.map(toAttachmentInput)
  const value = text.trim()
  const editingHasMedia = Boolean(editing?.attachments?.length)
  const hasContent = Boolean(value) || attachmentInputs.length > 0 || Boolean(editing && editingHasMedia)

  // 内部聊天仅提示当前参与者；商务沟通的内部备注可 @ 全部同事，对外回复不触发内部 @ 列表
  const participantMemberIds = useMemo(() => {
    const ids = new Set<string>()
    for (const p of chat.participants ?? []) {
      if (p.type === "member" && p.id !== me.data?.id) ids.add(p.id)
    }
    if (ids.size === 0 && chat.peer?.type === "member" && chat.peer.id !== me.data?.id) {
      ids.add(chat.peer.id)
    }
    return ids
  }, [chat.participants, chat.peer, me.data?.id])

  const mentionCandidates = useMemo(() => {
    if (isExternal) {
      return note ? allMembers.filter((m) => m.id !== me.data?.id) : []
    }
    return allMembers.filter((m) => participantMemberIds.has(m.id))
  }, [allMembers, isExternal, me.data?.id, note, participantMemberIds])

  // 外部商务对外回复走客户/外部群语言（Telegram 个人号未开启会话自动翻译时默认直接发原文）；
  // 内部聊天和商务备注走统一的内部接收者推导（@ 提及同事 → 会话直接参与成员）。
  const defaultTarget = useMemo(() => {
    if (isExternal && !note) {
      if (chat.channel?.kind === "telegram_account" && !chat.auto_translate) {
        return ""
      }
      return chat.language ?? ""
    }
    const directLanguages: (string | undefined)[] = []
    if (!isExternal && chat.mode === "direct") {
      directLanguages.push(chat.peer?.language)
    }
    for (const p of chat.participants ?? []) {
      if (p.type === "member" && p.id !== me.data?.id) directLanguages.push(p.language)
    }
    return resolveInternalTargetLanguage({
      mentionIds,
      directLanguages,
      membersById,
      myId: me.data?.id,
      myLang: me.data?.language,
    })
  }, [chat.language, chat.mode, chat.participants, chat.peer?.language, isExternal, mentionIds, membersById, me.data?.id, me.data?.language, note])

  const isBotSlashCmd = isExternal && !note && isSlashCommand(value)
  const preview = useComposerTranslation({
    conversationId: chat.id,
    text: isBotSlashCmd ? "" : value,
    defaultTarget,
    myLang: me.data?.language,
    mode: isExternal && !note ? "replace" : "verified",
    previewMode: isExternal && !note ? "outbound" : "internal",
    mentions: !isExternal || note ? mentionIds : undefined,
  })
  const hasActiveComposerContext = Boolean(editing || queue.items.length > 0 || preview.expanded || dragging)
  const mobile = useMobileComposer({
    textareaRef: area,
    activeContext: hasActiveComposerContext,
    canAutoCollapse: !value && !hasActiveComposerContext && !preview.confirming,
  })

  const send = useMutation({
    mutationFn: (vars: { translation?: ConversationTranslation; autoTranslate?: ConversationAutoTranslateRequest }) => {
      if (editing && !note) {
        return tenantApi.conversation.itemEdit(chat.id, editing.id, {
          text: value,
          translation: vars.translation,
          auto_translate: vars.autoTranslate,
        })
      }
      const ids = mentionCandidates.filter((m) => mentionIds.includes(m.id) && value.includes(`@${m.name}`)).map((m) => m.id)
      return tenantApi.chat.messageSend(chat.id, {
        text: value || undefined,
        mentions: ids.length > 0 ? ids : undefined,
        attachments: attachmentInputs.length > 0 ? attachmentInputs : undefined,
        note: note || undefined,
        translation: vars.translation,
        auto_translate: vars.autoTranslate,
      })
    },
    onSuccess: () => {
      clearDraft(chat.id)
      setText("")
      setMentionIds([])
      onClearEditing?.()
      queue.clear()
      preview.reset()
      if (mobile.isMobile) mobile.collapse()
      void queryClient.invalidateQueries({ queryKey: kit.queries.chat.key() })
      void queryClient.invalidateQueries({ queryKey: [...kit.queries.conversation.key(), "timeline", chat.id] })
    },
    onError: (err) => notifyError(err),
  })

  const submit = async (options?: { skipTranslation?: boolean }) => {
    if (!hasContent || queue.uploading || queue.hasError || send.isPending || preview.pending) return
    const prep = await preview.prepareSubmit({ skipTranslation: options?.skipTranslation || isBotSlashCmd })
    if (!prep.send) return
    send.mutate({ translation: prep.translation, autoTranslate: prep.autoTranslate })
  }

  const canUseBotCommands = Boolean(
    isExternal && chat.mode === "group" && chat.channel?.kind === "telegram_account" && !note && !editing && botCommands.length > 0,
  )
  const multiBotGroup = useMemo(() => hasMultipleBots(botCommands), [botCommands])
  const textRef = useRef(text)
  textRef.current = text
  const caretRef = useRef(text.length)
  const botMenuManualRef = useRef(false)
  const fillCommandRef = useRef<(cmd: ConversationExternalBotCommand) => void>(() => {})

  const triggerRules = useMemo(
    () => [
      textTriggerRule({
        id: "mention",
        trigger: "@",
        enabled: mentionCandidates.length > 0,
        items: (q) => mentionCandidates.filter((m) => m.name.toLowerCase().includes(q.toLowerCase())).slice(0, 6),
        getKey: (m) => m.id,
        renderItem: (m: MemberTenantMember) => (
          <Group gap="xs" wrap="nowrap">
            <Avatar src={m.avatar_url || undefined} size={22} name={m.name} color="initials" />
            <Text size="sm" truncate>
              {m.name}
            </Text>
            <Text size="xs" c="dimmed" ml="auto">
              {m.role_name}
            </Text>
          </Group>
        ),
        onSelect: (m, { replace }) => {
          setMentionIds((all) => (all.includes(m.id) ? all : [...all, m.id]))
          replace(`@${m.name} `)
        },
      }),
      textTriggerRule({
        id: "bot-command",
        trigger: "/",
        enabled: canUseBotCommands,
        items: (q) => {
          if (!botMenuManualRef.current && !isLeadingSlashTrigger(textRef.current, caretRef.current)) {
            return []
          }
          return matchBotCommands(botCommands, q)
        },
        getKey: (cmd) => botCommandKey(cmd),
        renderItem: (cmd: ConversationExternalBotCommand) => (
          <Group gap="xs" wrap="nowrap" align="center">
            <Avatar size={24} radius="xl" name={cmd.bot_name} color="initials" style={{ flex: "none" }} />
            <Stack gap={0} style={{ flex: 1, minWidth: 0 }}>
              <Group gap={4} wrap="nowrap" style={{ minWidth: 0 }}>
                <Text size="sm" fw={600} c="brand" truncate>
                  /{cmd.command}
                </Text>
                {multiBotGroup && cmd.bot_username && (
                  <Text size="xs" c="dimmed" truncate>
                    @{cmd.bot_username}
                  </Text>
                )}
              </Group>
              {cmd.description && (
                <Text size="xs" c="dimmed" lineClamp={1} lh={1.35}>
                  {cmd.description}
                </Text>
              )}
            </Stack>
            <Tooltip label={t("chat.bot_commands_fill")} openDelay={300}>
              <Box
                component="span"
                role="button"
                aria-label={t("chat.bot_commands_fill")}
                style={{
                  flex: "none",
                  display: "inline-flex",
                  alignItems: "center",
                  justifyContent: "center",
                  width: 22,
                  height: 22,
                  borderRadius: "var(--mantine-radius-xs)",
                  color: "var(--mantine-color-dimmed)",
                }}
                onMouseDown={(e) => {
                  e.preventDefault()
                  e.stopPropagation()
                  fillCommandRef.current(cmd)
                }}
              >
                <IconArrowUpLeft size={14} />
              </Box>
            </Tooltip>
          </Group>
        ),
        onSelect: (cmd, { replace, close }) => {
          botMenuManualRef.current = false
          const formatted = formatBotCommand(cmd, botCommands)
          const cur = textRef.current
          const canDirectSend =
            Boolean(onSendCommand) &&
            !sendingCommand &&
            attachmentInputs.length === 0 &&
            (cur.trim() === "" || isLeadingSlashTrigger(cur, cur.length))
          if (canDirectSend && onSendCommand) {
            clearDraft(chat.id)
            setText("")
            preview.reset()
            close()
            if (mobile.isMobile) mobile.collapse()
            onSendCommand(formatted)
            return
          }
          replace(`${formatted} `)
        },
      }),
    ],
    [
      attachmentInputs.length,
      botCommands,
      canUseBotCommands,
      chat.id,
      mentionCandidates,
      mobile,
      multiBotGroup,
      onSendCommand,
      preview,
      sendingCommand,
      t,
    ],
  )

  const handleTextChange = useCallback(
    (next: string) => {
      setText(next)
      if (next.trim() && !note) onTyping()
    },
    [note, onTyping],
  )

  const trigger = useTextTrigger({
    ref: area,
    value: text,
    onChange: handleTextChange,
    rules: triggerRules,
  })

  useEffect(() => {
    if (!trigger.opened) {
      botMenuManualRef.current = false
    }
  }, [trigger.opened])

  // 将选中的机器人命令填入输入框（带尾随空格）而不立即发送，供用户继续补充参数（对应 Telegram 桌面端 Tab 行为）
  const fillBotCommand = useCallback(
    (cmd: ConversationExternalBotCommand) => {
      botMenuManualRef.current = false
      const formatted = `${formatBotCommand(cmd, botCommands)} `
      const cur = textRef.current
      const el = area.current
      const caret = el?.selectionStart ?? caretRef.current
      let next: string
      let nextCaret: number
      if (isLeadingSlashTrigger(cur, caret)) {
        next = formatted + cur.slice(caret)
        nextCaret = formatted.length
      } else {
        const safeCaret = Math.max(0, Math.min(caret, cur.length))
        next = cur.slice(0, safeCaret) + formatted + cur.slice(safeCaret)
        nextCaret = safeCaret + formatted.length
      }
      caretRef.current = nextCaret
      handleTextChange(next)
      trigger.close()
      requestAnimationFrame(() => {
        const target = area.current
        if (!target) return
        target.focus()
        target.setSelectionRange(nextCaret, nextCaret)
      })
    },
    [botCommands, handleTextChange, trigger],
  )
  fillCommandRef.current = fillBotCommand

  const switchMode = useCallback(
    (nextMode: DraftMode) => {
      if (nextMode === replyMode) return
      setReplyMode(nextMode)
      preview.setTarget("")
      preview.reset()
      trigger.close()
    },
    [preview, replyMode, trigger],
  )

  // 非输入态按 R 聚焦回复，商务沟通中按 N 切到内部备注并展开聚焦到末尾
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.metaKey || e.ctrlKey || e.altKey || e.shiftKey || isTypingTarget(e.target)) return
      const key = e.key.toLowerCase()
      if (key === "r") {
        e.preventDefault()
        switchMode("reply")
        mobile.expand()
      } else if (key === "n" && isExternal) {
        e.preventDefault()
        switchMode("note")
        mobile.expand()
      }
    }
    window.addEventListener("keydown", onKeyDown)
    return () => window.removeEventListener("keydown", onKeyDown)
  }, [isExternal, mobile, switchMode])

  const canSubmit = hasContent && !queue.uploading && !queue.hasError && !send.isPending && !preview.pending
  const sendHint = ctrlEnterSend ? t("inbox.ctrl_enter_hint", { key: sendModKey }) : t("inbox.enter_hint")
  const mainLabel = preview.confirming ? t("inbox.confirm_send") : note ? t("inbox.add_note") : t("inbox.send")

  const willAutoTranslateExternal =
    isExternal &&
    !note &&
    preview.enabled &&
    Boolean(preview.effectiveLang) &&
    (!me.data?.language || !sameLanguage(preview.effectiveLang, me.data.language))

  const placeholder = isExternal
    ? note
      ? t("inbox.note_placeholder")
      : willAutoTranslateExternal
        ? t("inbox.reply_placeholder_auto_translate", { lang: languageName(preview.effectiveLang, ui) })
        : t("chat.business_reply_placeholder")
    : t("chat.composer_placeholder")

  const hasHead = isExternal || dragging

  return (
    <Box
      ref={mobile.containerRef}
      className="inbox-composer"
      onDragEnter={(e) => {
        if (!e.dataTransfer.types.includes("Files")) return
        e.preventDefault()
        dragDepth.current++
        setDragging(true)
      }}
      onDragOver={(e) => {
        if (!e.dataTransfer.types.includes("Files")) return
        e.preventDefault()
      }}
      onDragLeave={() => {
        if (dragDepth.current === 0) return
        dragDepth.current--
        if (dragDepth.current === 0) setDragging(false)
      }}
      onDrop={(e) => {
        dragDepth.current = 0
        setDragging(false)
        queue.handleDrop(e)
      }}
    >
      {mobile.collapsed ? (
        <MobileComposerBar
          placeholder={placeholder}
          draftText={text}
          attachmentCount={queue.items.length}
          modeIcon={note ? <IconLock size={14} className="inbox-note-accent" style={{ flex: "none" }} /> : undefined}
          tone={note ? "note" : "default"}
          onExpand={mobile.expand}
          onAttach={(files) => queue.add(files)}
          attachAccept={ATTACHMENT_ACCEPT}
        />
      ) : (
        <>
          {!note && editing && (
        <Paper withBorder radius="md" px="xs" py={6} mb={8} bg="var(--mantine-color-bright-blue-light)">
          <Group gap={6} wrap="nowrap">
            <IconPencil size={13} style={{ flex: "none", color: "var(--mantine-color-bright-blue-6)" }} />
            <Stack gap={0} style={{ flex: 1, minWidth: 0 }}>
              <Text size="xs" fw={600} c="bright-blue">
                {t("inbox.editing_message")}
              </Text>
              <Text size="xs" c="dimmed" truncate>
                {(editing.content.original || editing.content.text || "…").slice(0, 80)}
              </Text>
            </Stack>
            <ActionIcon
              size={18}
              variant="subtle"
              color="gray"
              onClick={() => {
                onClearEditing?.()
                setText("")
              }}
              aria-label={t("inbox.cancel")}
            >
              <IconX size={12} />
            </ActionIcon>
          </Group>
        </Paper>
      )}
      <Box className="inbox-composer-box" data-note={note || undefined} data-dragging={dragging || undefined}>
        <TriggerMenu
          trigger={trigger}
          position="top"
          width={trigger.activeRule?.id === "bot-command" ? "min(100%, 380px)" : "min(100%, 280px)"}
          maxHeight={trigger.activeRule?.id === "bot-command" ? 280 : 240}
          header={
            trigger.activeRule?.id === "bot-command" ? (
              <Group justify="space-between" gap="xs" px={6} py={4} wrap="nowrap">
                <Text size="xs" fw={600}>
                  {t("chat.bot_commands_menu")}
                </Text>
                <Text size="xs" c="dimmed">
                  {t("chat.bot_commands_hint")}
                </Text>
              </Group>
            ) : undefined
          }
          empty={trigger.activeRule?.id === "bot-command" ? t("chat.bot_commands_empty") : undefined}
        />
        {hasHead && (
          <Group gap="xs" className="inbox-composer-head" data-tn-density="inspector" wrap="wrap">
            {isExternal && (
              <Tooltip label={t("inbox.switch_mode_hint", { key: modeKey })} openDelay={350}>
                <SegmentedControl
                  value={replyMode}
                  onChange={(v) => switchMode(v as DraftMode)}
                  data={[
                    { value: "reply", label: t("inbox.mode_reply") },
                    { value: "note", label: t("inbox.mode_note") },
                  ]}
                />
              </Tooltip>
            )}
            {isExternal && note && (
              <Group gap={4} wrap="nowrap">
                <IconLock size={12} className="inbox-note-accent" style={{ flex: "none" }} />
                <Text size="xs" className="inbox-note-accent">
                  {t("chat.business_note_hint")}
                </Text>
              </Group>
            )}
            {(dragging || mobile.isMobile) && (
              <Group gap="xs" ml="auto" wrap="nowrap">
                {dragging && (
                  <Text size="xs" c="brand" fw={500}>
                    {t("inbox.attach_drop")}
                  </Text>
                )}
                {mobile.isMobile && <MobileComposerCollapseButton onClick={mobile.collapse} />}
              </Group>
            )}
          </Group>
        )}

        <AttachmentStrip items={queue.items} onRemove={queue.remove} onRetry={queue.retry} />

        <Box className="inbox-composer-main" data-split={preview.expanded || undefined}>
          <Box
            className="inbox-composer-body"
            onClick={(e) => {
              if (e.target === e.currentTarget) area.current?.focus()
            }}
          >
            <Textarea
              ref={area}
              variant="unstyled"
              size="md"
              classNames={{ input: "inbox-composer-input" }}
              value={text}
              onChange={(e) => {
                botMenuManualRef.current = false
                const nextVal = e.currentTarget.value
                const caret = e.currentTarget.selectionStart
                textRef.current = nextVal
                caretRef.current = caret ?? nextVal.length
                trigger.handleChange(nextVal, caret)
              }}
              onPaste={(e) => queue.handlePaste(e)}
              onKeyDown={(e) => {
                if (e.nativeEvent.isComposing) return
                if (isExternal && (e.metaKey || e.ctrlKey) && !e.shiftKey && !e.altKey && e.key.toLowerCase() === "i") {
                  e.preventDefault()
                  switchMode(replyMode === "reply" ? "note" : "reply")
                  return
                }
                if (trigger.opened && trigger.activeRule?.id === "bot-command" && e.key === "Tab" && trigger.items.length > 0) {
                  e.preventDefault()
                  const active = trigger.items[trigger.activeIndex] as ConversationExternalBotCommand | undefined
                  if (active) fillBotCommand(active)
                  return
                }
                if (trigger.handleKeyDown(e)) return
                const hitSend = ctrlEnterSend
                  ? e.key === "Enter" && (e.ctrlKey || e.metaKey) && !e.shiftKey && !e.altKey
                  : e.key === "Enter" && !e.shiftKey && !e.ctrlKey && !e.metaKey && !e.altKey
                if (hitSend && canSubmit) {
                  e.preventDefault()
                  void submit()
                }
              }}
              placeholder={placeholder}
              autosize
              minRows={mobile.isMobile ? 2 : 3}
              maxRows={mobile.isMobile ? 5 : 10}
              maxLength={10000}
              aria-label={placeholder}
            />
          </Box>
          {preview.expanded && (
            <InlineTranslationPane
              hasText={Boolean(value)}
              myLang={me.data?.language}
              preview={preview}
              ctrlEnterSend={ctrlEnterSend}
              onSendWithoutTranslation={() => void submit({ skipTranslation: true })}
              onSubmit={() => void submit()}
            />
          )}
        </Box>

        <Group gap={6} className="inbox-composer-foot" data-tn-density="dense">
          {mobile.isMobile && !hasHead && <MobileComposerCollapseButton onClick={mobile.collapse} />}
          {canUseBotCommands && (
            <Tooltip label={t("chat.bot_commands_menu")}>
              <ActionIcon
                variant={trigger.opened && trigger.activeRule?.id === "bot-command" ? "light" : "subtle"}
                color={trigger.opened && trigger.activeRule?.id === "bot-command" ? "brand" : "gray"}
                size="input-sm"
                aria-label={t("chat.bot_commands_menu")}
                onPointerDown={(e) => e.stopPropagation()}
                onMouseDown={(e) => {
                  e.preventDefault()
                  if (trigger.opened && trigger.activeRule?.id === "bot-command") {
                    botMenuManualRef.current = false
                    trigger.close()
                    return
                  }
                  botMenuManualRef.current = true
                  caretRef.current = area.current?.selectionStart ?? textRef.current.length
                  trigger.open("bot-command")
                }}
              >
                <IconSlash size={16} />
              </ActionIcon>
            </Tooltip>
          )}
          <FileButton
            resetRef={resetFile}
            multiple
            accept={ATTACHMENT_ACCEPT}
            onChange={(files) => {
              if (files.length > 0) queue.add(files)
              resetFile.current?.()
            }}
          >
            {(props) => (
              <Tooltip label={t("inbox.attach")}>
                <ActionIcon {...props} variant="subtle" color="gray" size="input-sm" aria-label={t("inbox.attach")}>
                  <IconPaperclip size={16} />
                </ActionIcon>
              </Tooltip>
            )}
          </FileButton>

          {preview.confirming && (
            <Text size="xs" c="brand" ml={4}>
              {ctrlEnterSend ? t("inbox.ctrl_enter_again", { key: sendModKey }) : t("inbox.enter_again")}
            </Text>
          )}

          <ComposerSendArea
            preview={preview}
            myLang={me.data?.language}
            label={mainLabel}
            sendHint={sendHint}
            note={note}
            disabled={!canSubmit}
            loading={send.isPending || preview.pending}
            onSend={() => void submit()}
            menu={
              willAutoTranslateExternal && (
                <>
                  <Menu.Item onClick={() => void submit()}>{t("inbox.send")}</Menu.Item>
                  <Menu.Item onClick={() => void submit({ skipTranslation: true })}>{t("inbox.send_original")}</Menu.Item>
                </>
              )
            }
          />
        </Group>
      </Box>
        </>
      )}
    </Box>
  )
}
