import type { ConversationKind, ConversationUnreadItemDTO } from "@agents-desk/client/tenant"
import {
  Avatar,
  Badge,
  Box,
  Button,
  Center,
  Group,
  Indicator,
  Loader,
  Skeleton,
  Stack,
  Text,
  ThemeIcon,
  Tooltip,
  UnstyledButton,
} from "@mantine/core"
import { infiniteQueryOptions, useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { IconAt, IconChecks, IconFlame, IconTicket, IconUsersGroup } from "@tabler/icons-react"
import {
  EmptyState,
  notifyError,
  notifySuccess,
  PaneBody,
  PaneHeader,
  useLanguage,
  useT,
  useTimeZone,
} from "@go-tenon/ui"
import { type ReactNode, useCallback, useEffect, useMemo, useRef } from "react"
import { kit, tenantApi } from "../api"
import { prefetchChat } from "../chat/data"
import { ContactAvatar, contactDisplayName } from "../contacts/display"
import { useListKeys } from "../layout"
import { prefetchTicket } from "../tickets/meta"
import { previewSummary } from "./Attachments"
import { channelColor, ChannelIcon } from "./channel-badge"
import { prefetchConversation, useMe, useMembers } from "./data"
import { type FillWatcher, useFillVisible } from "./fill"
import { activity } from "./format"

/** unreadListQuery 是收件箱顶部“未读”统一视图的游标分页查询（供路由 loader 与列表共用）。 */
export function unreadListQuery() {
  return infiniteQueryOptions({
    queryKey: [...kit.queries.conversation.key(), "unread-list"],
    queryFn: ({ pageParam }) =>
      tenantApi.conversation.unreadList({
        cursor: pageParam || undefined,
        per_page: 30,
      }),
    initialPageParam: "",
    getNextPageParam: (last) => last.next_cursor ?? undefined,
  })
}

/** flattenUnread 把游标分页的未读条目展平并按 ID 去重。 */
export function flattenUnread(pages: { items: ConversationUnreadItemDTO[] }[] | undefined): ConversationUnreadItemDTO[] {
  if (!pages) return []
  const seen = new Set<string>()
  const out: ConversationUnreadItemDTO[] = []
  for (const page of pages) {
    for (const item of page.items) {
      if (seen.has(item.id)) continue
      seen.add(item.id)
      out.push(item)
    }
  }
  return out
}

/**
 * UnreadList 是收件箱顶部“未读”统一入口的列表栏：
 * 1:1 展示导致最左侧图标栏红标的全部未读会话（客服、@我、工单、内部聊天与商务沟通），按最新消息倒序排列，
 * 支持键盘 J/K 快速逐条清理与“全部标为已读”。
 */
export function UnreadList({
  openId,
  open,
}: {
  openId?: string
  open: (id: string, kind: ConversationKind) => void
}): ReactNode {
  const t = useT()
  const me = useMe()
  const queryClient = useQueryClient()
  const translation = useQuery(kit.queries.translation.settings())
  const watch = useFillVisible(translation.data?.enabled ?? false, me.data?.language)
  const list = useInfiniteQuery(unreadListQuery())
  const items = flattenUnread(list.data?.pages)
  const byId = useMemo(() => new Map(items.map((x) => [x.id, x])), [items])

  const readAll = useMutation({
    mutationFn: () => tenantApi.conversation.readAll(),
    onSuccess: () => {
      notifySuccess(t("inbox.marked_all_read"))
      void queryClient.invalidateQueries({ queryKey: kit.queries.conversation.key() })
      void queryClient.invalidateQueries({ queryKey: kit.queries.chat.key() })
      void queryClient.invalidateQueries({ queryKey: kit.queries.ticket.key() })
    },
    onError: (err) => notifyError(err),
  })

  const idsKey = items.map((x) => x.id).join("\n")
  const ids = useMemo(() => (idsKey ? idsKey.split("\n") : []), [idsKey])
  const warm = useCallback(
    (id: string) => {
      const item = byId.get(id)
      if (!item) return
      if (item.kind === "chat") void prefetchChat(queryClient, id)
      else if (item.kind === "ticket") void prefetchTicket(queryClient, id)
      else void prefetchConversation(queryClient, id)
    },
    [byId, queryClient],
  )
  const openById = useCallback(
    (id: string) => {
      const item = byId.get(id)
      open(id, item?.kind ?? "service")
    },
    [byId, open],
  )
  useListKeys(ids, openId, openById, warm)

  const end = useRef<HTMLDivElement>(null)
  useEffect(() => {
    const el = end.current
    if (!el) return
    const io = new IntersectionObserver((entries) => {
      if (entries[0].isIntersecting && list.hasNextPage && !list.isFetchingNextPage) {
        void list.fetchNextPage()
      }
    })
    io.observe(el)
    return () => io.disconnect()
  }, [list])

  return (
    <Stack gap={0} h="100%">
      <PaneHeader
        showNavToggle
        title={
          <Group gap={6} wrap="nowrap" style={{ minWidth: 0 }}>
            <Text fw={600} size="sm" truncate lh={1.25}>
              {t("inbox.box_unread")}
            </Text>
            {items.length > 0 && (
              <Badge size="xs" variant="light" color="red" style={{ flex: "none", fontVariantNumeric: "tabular-nums" }}>
                {items.length}
              </Badge>
            )}
          </Group>
        }
        actions={
          items.length > 0 ? (
            <Tooltip label={t("inbox.mark_all_read")} openDelay={300}>
              <Button
                size="compact-xs"
                variant="subtle"
                color="gray"
                leftSection={<IconChecks size={14} stroke={1.6} />}
                loading={readAll.isPending}
                onClick={() => readAll.mutate()}
              >
                {t("inbox.mark_all_read")}
              </Button>
            </Tooltip>
          ) : undefined
        }
      />

      <PaneBody>
        {list.isPending ? (
          <Stack gap={0}>
            {[0, 1, 2, 3, 4].map((i) => (
              <Box key={i} px="var(--tn-pane-px)" py={10} className="inbox-row">
                <Group gap="sm" wrap="nowrap" w="100%">
                  <Skeleton circle h={36} w={36} style={{ flex: "none" }} />
                  <Stack gap={6} style={{ flex: 1 }}>
                    <Group justify="space-between">
                      <Skeleton h={12} w="52%" radius="sm" />
                      <Skeleton h={10} w={36} radius="sm" />
                    </Group>
                    <Skeleton h={11} w="78%" radius="sm" />
                  </Stack>
                </Group>
              </Box>
            ))}
          </Stack>
        ) : list.isError ? (
          <EmptyState
            title={t("common.load_failed")}
            action={
              <Button size="xs" variant="light" onClick={() => void list.refetch()}>
                {t("common.retry")}
              </Button>
            }
          />
        ) : items.length === 0 ? (
          <EmptyState
            icon={<IconChecks size={22} stroke={1.6} />}
            title={t("inbox.unread_empty")}
            description={t("inbox.unread_empty_hint")}
          />
        ) : (
          items.map((item) => (
            <UnreadRow
              key={item.id}
              item={item}
              active={item.id === openId}
              watch={watch}
              onHover={() => warm(item.id)}
              onClick={() => open(item.id, item.kind)}
            />
          ))
        )}
        <div ref={end} />
        {list.isFetchingNextPage && (
          <Center p="sm">
            <Loader size="xs" />
          </Center>
        )}
      </PaneBody>
    </Stack>
  )
}

/** UnreadRow 渲染统一未读流中的单条会话摘要，直观标明来源（客服/工单/内部聊天/商务渠道）、@我 与未读消息条数。 */
function UnreadRow({
  item,
  active,
  watch,
  onHover,
  onClick,
}: {
  item: ConversationUnreadItemDTO
  active: boolean
  watch: FillWatcher
  onHover: () => void
  onClick: () => void
}): ReactNode {
  const t = useT()
  const ui = useLanguage()
  const zone = useTimeZone()
  const me = useMe()
  const { byId } = useMembers()

  const title = (() => {
    if (item.kind === "ticket") return item.title || `#${item.ticket_number ?? ""}`
    if (item.kind === "chat") {
      if (item.chat_mode === "group") return item.title || t("chat.untitled_group")
      if (item.chat_scope === "external") return item.contact?.name || item.title || t("inbox.visitor")
      return item.peer?.name || item.title || t("chat.unknown_peer")
    }
    if (item.external_group) return item.external_group.name || item.external_group.external_id || t("inbox.customer_group")
    return item.contact ? contactDisplayName(item.contact, t) : item.title || t("inbox.visitor")
  })()

  const rawPreview = previewSummary(item.preview, item.preview_attachment, t, item.preview_recalled)
  let senderPrefix = ""
  if (item.preview_actor && rawPreview) {
    if (item.preview_actor.type === "member") {
      const name = item.preview_actor.id === me.data?.id ? t("inbox.you") : (byId.get(item.preview_actor.id)?.name ?? "")
      if (name) senderPrefix = `${name}: `
    } else if (item.preview_actor.type === "external_user") {
      const name = item.preview_actor.name || item.preview_actor.external_id || ""
      if (name) senderPrefix = `${name}: `
    } else if (item.kind === "chat" && item.chat_mode === "group" && item.preview_actor.type === "contact") {
      const name = item.preview_actor.name || item.contact?.name || t("inbox.visitor")
      if (name) senderPrefix = `${name}: `
    }
  }
  const previewText = rawPreview ? `${senderPrefix}${rawPreview}` : "\u00A0"

  const chColor = item.channel ? channelColor(item.channel.kind) : "brand"
  const sourceLabel = (() => {
    if (item.kind === "ticket") return `#${item.ticket_number ?? ""}`
    if (item.kind === "chat") {
      if (item.chat_scope === "external") return item.channel?.name || t("chat.business_section")
      return t("chat.internal_section")
    }
    return item.channel?.name || t("inbox.source_service")
  })()

  const avatar = (() => {
    if (item.kind === "ticket") {
      return (
        <ThemeIcon size={36} radius="xl" variant="light" color="brand" style={{ flex: "none" }}>
          <IconTicket size={18} stroke={1.6} />
        </ThemeIcon>
      )
    }
    if (item.kind === "chat") {
      if (item.chat_mode === "group") {
        return (
          <ThemeIcon
            size={36}
            radius="xl"
            variant="light"
            color={item.chat_scope === "external" ? chColor : "brand"}
            style={{ flex: "none" }}
          >
            <IconUsersGroup size={18} stroke={1.6} />
          </ThemeIcon>
        )
      }
      if (item.chat_scope === "external") {
        return <ContactAvatar contact={item.contact} size={36} />
      }
      return (
        <Indicator
          size={9}
          offset={3}
          position="bottom-end"
          color={item.peer?.status === "online" ? "green" : "gray"}
          withBorder
          style={{ flex: "none" }}
        >
          <Avatar size={36} radius="xl" name={title} color="initials" src={item.peer?.avatar_url || undefined} />
        </Indicator>
      )
    }
    if (item.external_group) {
      return (
        <Avatar size={36} radius="xl" color="bright-blue" variant="light" style={{ flex: "none" }}>
          <IconUsersGroup size={18} stroke={1.6} />
        </Avatar>
      )
    }
    return <ContactAvatar contact={item.contact} size={36} />
  })()

  return (
    <UnstyledButton
      ref={item.preview_untranslated && item.preview_item_id ? watch(item.preview_item_id) : undefined}
      onClick={onClick}
      onMouseEnter={onHover}
      onFocus={onHover}
      className="inbox-row"
      data-active={active || undefined}
      data-unread=""
      w="100%"
      px="var(--tn-pane-px)"
    >
      <Group gap={10} wrap="nowrap" align="center" w="100%" style={{ minWidth: 0 }}>
        {avatar}
        <Stack gap={3} style={{ flex: 1, minWidth: 0 }}>
          <Group gap={5} wrap="nowrap" style={{ minWidth: 0 }}>
            {item.channel && (
              <Box component="span" c={chColor} style={{ display: "inline-flex", alignItems: "center", flex: "none" }}>
                <ChannelIcon kind={item.channel.kind} size={13} />
              </Box>
            )}
            <Text size="sm" fw={700} className="inbox-row-title" truncate style={{ flex: 1, minWidth: 0 }}>
              {title}
            </Text>
            {item.mentioned && (
              <Tooltip label={t("inbox.box_mentions")} openDelay={250}>
                <Badge size="xs" variant="light" color="red" px={4} style={{ flex: "none" }}>
                  <IconAt size={11} stroke={2} style={{ verticalAlign: "-1px" }} />
                </Badge>
              </Tooltip>
            )}
            {item.priority === "high" && (
              <Tooltip label={t("inbox.priority_high")} openDelay={250}>
                <span className="inbox-priority-icon" aria-label={t("inbox.priority_high")}>
                  <IconFlame size={14} stroke={1.6} />
                </span>
              </Tooltip>
            )}
            <Text size="xs" fw={600} style={{ flex: "none", fontVariantNumeric: "tabular-nums" }}>
              {activity(item.last_message_at, ui, t, zone)}
            </Text>
          </Group>

          <Group gap={6} wrap="nowrap" style={{ minWidth: 0 }}>
            <Badge size="xs" variant="light" color="gray" maw={88} style={{ flex: "none", textTransform: "none" }}>
              {sourceLabel}
            </Badge>
            <Text size="xs" fw={500} truncate style={{ flex: 1, minWidth: 0 }}>
              {previewText}
            </Text>
            <Badge
              size="xs"
              circle={item.unread_count < 10}
              color="red"
              px={item.unread_count < 10 ? 0 : 5}
              style={{ flex: "none", fontVariantNumeric: "tabular-nums" }}
            >
              {item.unread_count > 99 ? "99+" : item.unread_count}
            </Badge>
          </Group>
        </Stack>
      </Group>
    </UnstyledButton>
  )
}
