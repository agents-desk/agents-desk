import type { ChatScope } from "@agents-desk/client/tenant"
import { Box } from "@mantine/core"
import { useQuery } from "@tanstack/react-query"
import { createFileRoute, Outlet, useNavigate, useParams } from "@tanstack/react-router"
import { Pane, preloadQueries, useCan, useNarrow } from "@go-tenon/ui"
import { useCallback, useEffect, useMemo, useState } from "react"
import { kit } from "../../api"
import { type ChatModeFilter, chatListQuery, useChat } from "../../chat/data"
import { ChatList } from "../../chat/List"
import { ChatNav, type ChatNavTarget, inChatGroup } from "../../chat/Nav"
import { NewChatModal } from "../../chat/NewChatModal"
import { NARROW_QUERY } from "../../layout"

/** ChatSearch 是聊天页的路由查询参数，决定二级导航中高亮的聊天分组与列表筛选模式（内部聊天或商务沟通）。 */
export interface ChatSearch {
  scope?: ChatScope
  filter?: Exclude<ChatModeFilter, "all">
  channel?: string
}

// 聊天模块（内部聊天与商务沟通）：一级图标栏第 2 位，铺满内容区（fullBleed）。
// 左侧由 ChatNav 提供二级导航，右侧是聊天列表与聊天窗口（子路由 $id）。
export const Route = createFileRoute("/$slug/chat")({
  staticData: { title: "nav.chat", icon: "chat", order: 2, permission: "conversations:read", fullBleed: true },
  validateSearch: (raw: Record<string, unknown>): ChatSearch => {
    const scope: ChatScope | undefined = raw.scope === "external" || raw.scope === "internal" ? raw.scope : undefined
    const filter: Exclude<ChatModeFilter, "all"> | undefined = raw.filter === "direct" || raw.filter === "group" ? raw.filter : undefined
    const channel = typeof raw.channel === "string" && raw.channel.trim() ? raw.channel.trim() : undefined
    return {
      scope,
      filter: scope === "external" ? undefined : filter,
      channel: scope === "external" ? channel : undefined,
    }
  },
  loaderDeps: ({ search }) => search,
  loader: ({ context, deps }) => {
    const scope = deps.scope ?? "internal"
    const mode = scope === "external" ? "all" : (deps.filter ?? "all")
    return preloadQueries(context.app.queryClient, [chatListQuery("", mode, scope, scope === "external" ? deps.channel : undefined)])
  },
  component: ChatLayout,
})

function ChatLayout() {
  const { slug } = Route.useParams()
  const search = Route.useSearch()
  const { id } = useParams({ strict: false }) as { id?: string }
  const navigate = useNavigate()
  const narrow = useNarrow(NARROW_QUERY)
  const [newOpen, setNewOpen] = useState(false)

  const scope: ChatScope = search.scope ?? "internal"
  const filter: ChatModeFilter = scope === "external" ? "all" : (search.filter ?? "all")
  const channelId = scope === "external" ? search.channel : undefined
  const activeNav: ChatNavTarget = { scope, filter: search.filter, channel: search.channel }
  const openChat = useChat(id ?? "")

  const can = useCan()
  const canUseBusiness = can("business-channels:use")
  const businessLinks = useQuery({ ...kit.queries.business.linkList(), enabled: canUseBusiness })
  const tgAccounts = useQuery({ ...kit.queries.tgaccount.list(), enabled: canUseBusiness })
  const chatUnread = useQuery(kit.queries.chat.unread())
  const firstExternalChannel =
    businessLinks.data?.[0]?.id ?? tgAccounts.data?.accounts[0]?.id ?? chatUnread.data?.channels[0]?.channel_id

  // 商务沟通按具体个人商务渠道浏览：从报表等处以 scope=external 跳转且未指定渠道时自动定位至首个可用商务渠道
  useEffect(() => {
    if (scope !== "external" || channelId || id || !firstExternalChannel) return
    void navigate({
      to: "/$slug/chat",
      params: { slug },
      search: { scope: "external", channel: firstExternalChannel },
      replace: true,
    })
  }, [channelId, firstExternalChannel, id, navigate, scope, slug])

  const channelName = useMemo(() => {
    if (!channelId) return undefined
    const link = businessLinks.data?.find((x) => x.id === channelId)
    if (link) return link.name
    const acc = tgAccounts.data?.accounts.find((x) => x.id === channelId)
    if (acc) return acc.name
    return chatUnread.data?.channels.find((x) => x.channel_id === channelId)?.channel_name
  }, [businessLinks.data, channelId, chatUnread.data?.channels, tgAccounts.data?.accounts])

  // 切换聊天分组：打开着的聊天属于目标分组时保持打开，否则回到目标分组的列表
  const selectGroup = (next: ChatNavTarget) => {
    const chatSearch: ChatSearch = {
      scope: next.scope === "external" ? "external" : undefined,
      filter: next.scope === "internal" ? next.filter : undefined,
      channel: next.scope === "external" ? next.channel : undefined,
    }
    void (id && openChat.data && inChatGroup(openChat.data, next)
      ? navigate({ to: "/$slug/chat/$id", params: { slug, id }, search: chatSearch })
      : navigate({ to: "/$slug/chat", params: { slug }, search: chatSearch }))
  }

  const open = useCallback(
    (nextId: string) =>
      void navigate({
        to: "/$slug/chat/$id",
        params: { slug, id: nextId },
        search: {
          scope: search.scope,
          filter: search.filter,
          channel: search.channel,
        },
      }),
    [navigate, search.channel, search.filter, search.scope, slug],
  )

  const goBusinessSettings = useCallback(() => {
    void navigate({ to: "/$slug/settings/business-channels", params: { slug } })
  }, [navigate, slug])

  return (
    <>
      <ChatNav active={activeNav} onSelect={selectGroup} onNewChat={() => setNewOpen(true)} />
      <Box style={{ display: "flex", height: "100%" }}>
        {(!narrow || !id) && (
          <Pane
            width={narrow ? "100%" : undefined}
            border={narrow ? "none" : "right"}
            resizable={!narrow && { storageKey: "chat-list", defaultWidth: 320, min: 260, max: 420, side: "right" }}
          >
            <ChatList
              scope={scope}
              mode={filter}
              channelId={channelId}
              channelName={channelName}
              openId={id}
              open={open}
              onNewChat={() => setNewOpen(true)}
              onManageBusinessChannels={canUseBusiness ? goBusinessSettings : undefined}
            />
          </Pane>
        )}
        {(!narrow || id) && (
          <Box style={{ flex: 1, minWidth: 0, display: "flex" }}>
            <Outlet />
          </Box>
        )}
      </Box>
      <NewChatModal opened={newOpen} onClose={() => setNewOpen(false)} onOpened={(chat) => open(chat.id)} />
    </>
  )
}
