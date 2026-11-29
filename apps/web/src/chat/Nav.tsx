import type { ChatScope, ConversationChatDTO } from "@agents-desk/client/tenant"
import { ActionIcon, Group, NavLink, Text, Tooltip } from "@mantine/core"
import { useQuery } from "@tanstack/react-query"
import { useNavigate, useParams } from "@tanstack/react-router"
import { IconMessageCircle, IconMessages, IconPlus, IconUsersGroup } from "@tabler/icons-react"
import { Fill, MenuBadge, RailSection, StatusDot, useCan, useT } from "@go-tenon/ui"
import type { ReactNode } from "react"
import { kit } from "../api"
import { ChannelIcon } from "../inbox/channel-badge"
import type { ChatModeFilter } from "./data"

/** ChatNavTarget 是二级导航中一个聊天分组的筛选条件：内部聊天（全部、单聊、群聊）或具体商务渠道。 */
export interface ChatNavTarget {
  scope: ChatScope
  filter?: Exclude<ChatModeFilter, "all">
  channel?: string
}

/** inChatGroup 报告聊天是否属于二级导航中的一个聊天分组：范围相同，内部聊天再看单聊或群聊，商务沟通再看所属的个人商务渠道。 */
export function inChatGroup(chat: ConversationChatDTO, group: ChatNavTarget): boolean {
  if (chat.scope !== group.scope) return false
  if (group.scope === "internal") return !group.filter || chat.mode === group.filter
  return !group.channel || chat.channel?.id === group.channel
}

/**
 * ChatNav 是聊天模块的二级导航（nav 插槽），分为两个分组：
 * - 内部聊天（全部、单聊、群聊）：红标统一按未读会话数计，与一级聊天图标角标守恒；
 * - 商务沟通：列出成员各自的商务链接、Telegram 个人号及参与协作的外部商务渠道，每行展示对应未读会话数。
 */
export function ChatNav({
  active,
  onSelect,
  onNewChat,
}: {
  active: ChatNavTarget
  onSelect: (next: ChatNavTarget) => void
  onNewChat: () => void
}): ReactNode {
  const t = useT()
  const can = useCan()
  const canUseBusiness = can("business-channels:use")
  const { slug } = useParams({ from: "/$slug" })
  const navigate = useNavigate()
  const unread = useQuery(kit.queries.chat.unread())
  const businessLinks = useQuery({ ...kit.queries.business.linkList(), enabled: canUseBusiness })
  const tgAccounts = useQuery({ ...kit.queries.tgaccount.list(), enabled: canUseBusiness })

  const internalUnread = unread.data?.internal_unread_chats ?? 0
  const externalUnread = unread.data?.external_unread_chats ?? 0
  const channelStats = unread.data?.channels ?? []
  const unreadByChannel = new Map(channelStats.map((c) => [c.channel_id, c.unread_chats]))

  const links = businessLinks.data ?? []
  const accounts = tgAccounts.data?.accounts ?? []
  const ownChannelIds = new Set([...links.map((x) => x.id), ...accounts.map((x) => x.id)])
  // 作为协作成员参与的非本人外部商务渠道同样展示在商务沟通分组下，保证入口与未读数可见
  const collabChannels = channelStats.filter((c) => !ownChannelIds.has(c.channel_id))
  const hasAnyBusinessChannel = links.length > 0 || accounts.length > 0 || collabChannels.length > 0

  const internal = active.scope === "internal"
  const external = active.scope === "external"

  return (
    <Fill name="nav">
      <RailSection
        title={
          <Group gap={6} wrap="nowrap">
            <span>{t("chat.internal_section")}</span>
            {internalUnread > 0 && (
              <span className="inbox-section-unread">
                <MenuBadge value={true} />
              </span>
            )}
          </Group>
        }
        collapsible
        storeKey="chat-internal"
        action={
          <Tooltip label={t("chat.new")} openDelay={300}>
            <ActionIcon size="xs" variant="subtle" color="gray" aria-label={t("chat.new")} onClick={onNewChat}>
              <IconPlus size={14} stroke={1.6} />
            </ActionIcon>
          </Tooltip>
        }
      >
        <NavLink
          label={t("chat.filter_all")}
          leftSection={<IconMessages size={16} stroke={1.6} />}
          rightSection={<MenuBadge value={internalUnread > 0 ? internalUnread : undefined} max={99} />}
          active={internal && !active.filter}
          onClick={() => onSelect({ scope: "internal" })}
        />
        <NavLink
          label={t("chat.filter_direct")}
          leftSection={<IconMessageCircle size={16} stroke={1.6} />}
          active={internal && active.filter === "direct"}
          onClick={() => onSelect({ scope: "internal", filter: "direct" })}
        />
        <NavLink
          label={t("chat.filter_group")}
          leftSection={<IconUsersGroup size={16} stroke={1.6} />}
          active={internal && active.filter === "group"}
          onClick={() => onSelect({ scope: "internal", filter: "group" })}
        />
      </RailSection>

      {(hasAnyBusinessChannel || canUseBusiness) && (
        <RailSection
          title={
            <Group gap={6} wrap="nowrap">
              <span>{t("chat.business_section")}</span>
              {externalUnread > 0 && (
                <span className="inbox-section-unread">
                  <MenuBadge value={true} />
                </span>
              )}
            </Group>
          }
          collapsible
          storeKey="chat-business"
        >
          {links.map((ch) => {
            const count = unreadByChannel.get(ch.id) ?? 0
            return (
              <NavLink
                key={ch.id}
                label={ch.name}
                leftSection={<ChannelIcon kind="business_link" size={16} />}
                rightSection={
                  count > 0 || !ch.enabled ? (
                    <Group gap={6} wrap="nowrap">
                      {count > 0 && <MenuBadge value={count} max={99} />}
                      {!ch.enabled && (
                        <Text size="xs" c="dimmed">
                          {t("business_channels.disabled_short")}
                        </Text>
                      )}
                    </Group>
                  ) : undefined
                }
                active={external && active.channel === ch.id}
                onClick={() => onSelect({ scope: "external", channel: ch.id })}
              />
            )
          })}

          {accounts.map((acc) => {
            const offline = !acc.enabled || acc.status !== "connected"
            const count = unreadByChannel.get(acc.id) ?? 0
            return (
              <NavLink
                key={acc.id}
                label={acc.name}
                leftSection={<ChannelIcon kind="telegram_account" size={16} />}
                rightSection={
                  offline || count > 0 ? (
                    <Group gap={6} wrap="nowrap">
                      {offline && <StatusDot color="gray" />}
                      {count > 0 && <MenuBadge value={count} max={99} />}
                    </Group>
                  ) : undefined
                }
                active={external && active.channel === acc.id}
                onClick={() => onSelect({ scope: "external", channel: acc.id })}
              />
            )
          })}

          {collabChannels.map((ch) => (
            <NavLink
              key={ch.channel_id}
              label={ch.channel_name}
              leftSection={<ChannelIcon kind={ch.channel_kind} size={16} />}
              rightSection={<MenuBadge value={ch.unread_chats > 0 ? ch.unread_chats : undefined} max={99} />}
              active={external && active.channel === ch.channel_id}
              onClick={() => onSelect({ scope: "external", channel: ch.channel_id })}
            />
          ))}

          {canUseBusiness && !businessLinks.isPending && !tgAccounts.isPending && !hasAnyBusinessChannel && (
            <NavLink
              label={
                <Text size="xs" c="dimmed">
                  {t("chat.business_setup_cta")}
                </Text>
              }
              leftSection={<IconPlus size={14} stroke={1.6} />}
              onClick={() => void navigate({ to: "/$slug/settings/business-channels", params: { slug } })}
            />
          )}
        </RailSection>
      )}
    </Fill>
  )
}
