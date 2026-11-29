// 工作区领域上下文菜单模块：集中封装会话、聊天、工单与联系人的右键菜单动作，
// 统一复用权限检查（useCan）、缓存失效与提示反馈，与列表行通过 useContextMenu 零入侵绑定。

import type {
  ContactDTO,
  ConversationAssignment,
  ConversationChatDTO,
  ConversationDTO,
  ConversationPriority,
  ConversationTicketDTO,
  TicketStatus,
} from "@agents-desk/client/tenant"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { useParams } from "@tanstack/react-router"
import {
  IconAlertOctagon,
  IconArrowBackUp,
  IconBan,
  IconBell,
  IconBellOff,
  IconCheck,
  IconCircleCheck,
  IconClock,
  IconCopy,
  IconExternalLink,
  IconFlag,
  IconHash,
  IconLink,
  IconMail,
  IconMailOpened,
  IconRefresh,
  IconRobot,
  IconShieldCheck,
  IconUser,
  IconUserOff,
  IconUserPlus,
  IconUsersGroup,
} from "@tabler/icons-react"
import {
  confirm,
  CONTEXT_MENU_PRIORITY,
  type ContextMenuEntry,
  type ContextMenuSection,
  copyToClipboard,
  notifyError,
  notifySuccess,
  useCan,
  useContextMenu,
  useT,
  useTimeZone,
} from "@go-tenon/ui"
import { type RefCallback } from "react"
import { kit, tenantApi } from "./api"
import { contactDisplayName } from "./contacts/display"
import { useBots, useMe, useMembers, useTeams } from "./inbox/data"
import { snoozeOptions } from "./inbox/menus"
import { invalidateTicket, TICKET_STATUSES, ticketStatusLabel } from "./tickets/meta"

/** 构造统一尺寸的菜单图标。 */
function icon(Component: typeof IconCopy) {
  return <Component size={15} stroke={1.6} />
}

/** 构造当前工作区内的完整可分享路径。 */
function appHref(path: string): string {
  if (typeof window === "undefined") return `/app${path}`
  return `${window.location.origin}/app${path}`
}

/** 复制指定文本并弹出轻量成功提示。 */
function copyWithToast(text: string, message: string): void {
  void copyToClipboard(text).then((ok) => {
    if (ok) notifySuccess(message)
  })
}

/** 在新浏览器标签页打开工作区内的指定路径。 */
function openNewTab(path: string): void {
  if (typeof window !== "undefined") {
    window.open(appHref(path), "_blank", "noopener,noreferrer")
  }
}

/**
 * 构建“指派给”可搜索级联子菜单：支持指派给我、成员、AI 机器人（可选）、团队收件箱与取消负责人。
 */
function buildAssignSubmenu({
  t,
  meId,
  others,
  assignee,
  teamId,
  members,
  bots,
  teams,
  onAssign,
}: {
  t: ReturnType<typeof useT>
  meId?: string
  others: boolean
  assignee?: ConversationDTO["assignee"]
  teamId?: string
  members: ReturnType<typeof useMembers>["list"]
  bots?: ReturnType<typeof useBots>["list"]
  teams: ReturnType<typeof useTeams>
  onAssign: (body: ConversationAssignment) => void
}): ContextMenuEntry | null {
  const mine = assignee?.type === "member" && assignee.id === meId
  if (!others && (!meId || mine)) return null
  const entries: ContextMenuEntry[] = []

  if (meId && !mine) {
    entries.push({
      type: "item",
      id: "assign.me",
      label: t("inbox.assign_me"),
      icon: icon(IconUserPlus),
      onSelect: () => onAssign({ assignee_type: "member", assignee_id: meId }),
    })
  }
  if (others) {
    for (const m of members) {
      if (m.id === meId) continue
      entries.push({
        type: "item",
        id: `assign.member.${m.id}`,
        label: m.status === "online" ? m.name : `${m.name} (${t("inbox.away")})`,
        icon: icon(IconUser),
        disabled: assignee?.type === "member" && assignee.id === m.id,
        onSelect: () => onAssign({ assignee_type: "member", assignee_id: m.id }),
      })
    }
    if (bots) {
      for (const b of bots) {
        entries.push({
          type: "item",
          id: `assign.bot.${b.id}`,
          label: b.name,
          icon: icon(IconRobot),
          disabled: assignee?.type === "bot" && assignee.id === b.id,
          onSelect: () => onAssign({ assignee_type: "bot", assignee_id: b.id }),
        })
      }
    }
    for (const team of teams) {
      if (team.status !== "active") continue
      entries.push({
        type: "item",
        id: `assign.team.${team.id}`,
        label: team.name,
        icon: icon(IconUsersGroup),
        disabled: teamId === team.id,
        onSelect: () => onAssign({ team_id: team.id }),
      })
    }
    if (assignee) {
      entries.push({
        type: "item",
        id: "assign.unassign",
        label: t("inbox.unassign"),
        icon: icon(IconUserOff),
        onSelect: () => onAssign({ assignee_id: "" }),
      })
    }
  }
  if (entries.length === 0) return null
  return {
    type: "submenu",
    id: "conversation.assign",
    label: t("inbox.assign"),
    icon: icon(IconUserPlus),
    searchable: entries.length > 6,
    entries,
  }
}

/**
 * useConversationContextMenu 为收件箱会话列表项绑定右键菜单：
 * 支持打开、新标签打开、标为已读、领取/指派、稍后处理、优先级、静音、关闭/重开、复制链接与垃圾标记。
 */
export function useConversationContextMenu<T extends HTMLElement = HTMLElement>(
  c: ConversationDTO,
  { active, onOpen }: { active: boolean; onOpen: () => void },
): RefCallback<T> {
  const t = useT()
  const can = useCan()
  const zone = useTimeZone()
  const { slug } = useParams({ from: "/$slug" })
  const queryClient = useQueryClient()
  const me = useMe()
  const { list: members } = useMembers()
  const { list: bots } = useBots()
  const teams = useTeams()

  const invalidate = () => {
    void queryClient.invalidateQueries({ queryKey: kit.queries.conversation.key() })
  }

  const assignMutation = useMutation({
    mutationFn: (body: ConversationAssignment) => tenantApi.conversation.assign(c.id, body),
    onSuccess: () => {
      notifySuccess(t("command.action_assigned"))
      invalidate()
    },
    onError: (err) => notifyError(err),
  })
  const closeMutation = useMutation({
    mutationFn: () => tenantApi.conversation.close(c.id),
    onSuccess: () => {
      notifySuccess(t("command.action_closed"))
      invalidate()
    },
    onError: (err) => notifyError(err),
  })
  const reopenMutation = useMutation({
    mutationFn: () => tenantApi.conversation.reopen(c.id),
    onSuccess: () => {
      notifySuccess(t("command.action_reopened"))
      invalidate()
    },
    onError: (err) => notifyError(err),
  })
  const snoozeMutation = useMutation({
    mutationFn: (until: string) => tenantApi.conversation.snooze(c.id, { until }),
    onSuccess: invalidate,
    onError: (err) => notifyError(err),
  })
  const priorityMutation = useMutation({
    mutationFn: (priority: ConversationPriority) => tenantApi.conversation.priority(c.id, { priority }),
    onSuccess: () => {
      notifySuccess(t("command.action_priority_updated"))
      invalidate()
    },
    onError: (err) => notifyError(err),
  })
  const muteMutation = useMutation({
    mutationFn: (muted: boolean) => tenantApi.conversation.mute(c.id, { muted }),
    onSuccess: (res) => {
      notifySuccess(t(res.muted ? "inbox.muted_done" : "inbox.unmuted_done"))
      invalidate()
    },
    onError: (err) => notifyError(err),
  })
  const readMutation = useMutation({
    mutationFn: () => tenantApi.conversation.read(c.id, { seq: c.last_seq }),
    onSuccess: () => {
      notifySuccess(t("context_menu.marked_read"))
      invalidate()
    },
    onError: (err) => notifyError(err),
  })
  const spamMutation = useMutation({
    mutationFn: () => tenantApi.conversation.markSpam(c.id, {}),
    onSuccess: () => {
      notifySuccess(t("inbox.marked_spam"))
      invalidate()
    },
    onError: (err) => notifyError(err),
  })
  const unspamMutation = useMutation({
    mutationFn: () => tenantApi.conversation.unmarkSpam(c.id),
    onSuccess: () => {
      notifySuccess(t("inbox.unmarked_spam"))
      invalidate()
    },
    onError: (err) => notifyError(err),
  })

  return useContextMenu<T>(() => {
    const path = `/${slug}/inbox/${c.id}`
    const canReply = can("conversations:reply")
    const canAssign = can("conversations:assign")
    const canClose = can("conversations:close")

    const navEntries: ContextMenuEntry[] = []
    if (!active) {
      navEntries.push({
        type: "item",
        id: "conv.open",
        label: t("context_menu.open"),
        icon: icon(IconMailOpened),
        onSelect: onOpen,
      })
    }
    navEntries.push({
      type: "item",
      id: "conv.open_new_tab",
      label: t("context_menu.open_new_tab"),
      icon: icon(IconExternalLink),
      onSelect: () => openNewTab(path),
    })
    if (c.unread && c.last_seq > 0) {
      navEntries.push({
        type: "item",
        id: "conv.mark_read",
        label: t("context_menu.mark_read"),
        icon: icon(IconCheck),
        onSelect: () => readMutation.mutate(),
      })
    }

    const actionEntries: ContextMenuEntry[] = []
    if (!c.spam_at) {
      const assignSub = buildAssignSubmenu({
        t,
        meId: me.data?.id,
        others: canAssign,
        assignee: c.assignee,
        teamId: c.team_id,
        members,
        bots,
        teams,
        onAssign: (body) => assignMutation.mutate(body),
      })
      if (assignSub) actionEntries.push(assignSub)

      if (canReply && c.status === "open") {
        actionEntries.push({
          type: "submenu",
          id: "conv.snooze",
          label: t("inbox.snooze"),
          icon: icon(IconClock),
          entries: () =>
            snoozeOptions(zone).map((opt) => ({
              type: "item",
              id: `conv.snooze.${opt.key}`,
              label: t(`inbox.snooze_${opt.key}` as const),
              onSelect: () => snoozeMutation.mutate(opt.until.toISOString()),
            })),
        })
      }

      if (canReply) {
        actionEntries.push({
          type: "submenu",
          id: "conv.priority",
          label: t("inbox.priority"),
          icon: icon(IconFlag),
          entries: [
            {
              type: "radio-group",
              id: "conv.priority.radio",
              value: c.priority,
              options: [
                { value: "normal", label: t("inbox.priority_normal") },
                { value: "high", label: t("inbox.priority_high") },
              ],
              onChange: (value) => {
                if (value !== c.priority) priorityMutation.mutate(value as ConversationPriority)
              },
            },
          ],
        })
      }

      if (canClose) {
        if (c.status === "closed") {
          actionEntries.push({
            type: "item",
            id: "conv.reopen",
            label: t("inbox.reopen"),
            icon: icon(IconRefresh),
            onSelect: () => reopenMutation.mutate(),
          })
        } else {
          actionEntries.push({
            type: "item",
            id: "conv.close",
            label: t("inbox.close"),
            icon: icon(IconCircleCheck),
            shortcut: "E",
            onSelect: () => closeMutation.mutate(),
          })
        }
      }
    }

    actionEntries.push({
      type: "item",
      id: "conv.mute",
      label: t(c.muted ? "inbox.unmute" : "inbox.mute"),
      icon: icon(c.muted ? IconBell : IconBellOff),
      onSelect: () => muteMutation.mutate(!c.muted),
    })

    const extraEntries: ContextMenuEntry[] = [
      {
        type: "item",
        id: "conv.copy_link",
        label: t("context_menu.copy_link"),
        icon: icon(IconLink),
        onSelect: () => copyWithToast(appHref(path), t("common.copied")),
      },
    ]

    if (canReply) {
      if (c.spam_at) {
        extraEntries.push({
          type: "item",
          id: "conv.unspam",
          label: t("inbox.unmark_spam"),
          icon: icon(IconArrowBackUp),
          onSelect: () => unspamMutation.mutate(),
        })
      } else {
        extraEntries.push({
          type: "item",
          id: "conv.spam",
          label: t("inbox.mark_spam"),
          icon: icon(IconAlertOctagon),
          danger: true,
          onSelect: () => {
            void confirm({
              title: t("inbox.mark_spam_confirm"),
              message: t("inbox.mark_spam_desc"),
              danger: true,
              confirmLabel: t("inbox.mark_spam"),
            }).then((ok) => {
              if (ok) spamMutation.mutate()
            })
          },
        })
      }
    }

    const sections: ContextMenuSection[] = [
      { id: "conv.nav", priority: CONTEXT_MENU_PRIORITY.primary, entries: navEntries },
      { id: "conv.actions", priority: CONTEXT_MENU_PRIORITY.primary + 1, entries: actionEntries },
      { id: "conv.extra", priority: CONTEXT_MENU_PRIORITY.secondary, entries: extraEntries },
    ]
    return { sections }
  })
}

/**
 * useChatContextMenu 为聊天列表项绑定右键菜单：支持打开、新标签打开、标为已读、静音与复制链接。
 */
export function useChatContextMenu<T extends HTMLElement = HTMLElement>(
  chat: ConversationChatDTO,
  { active, onOpen }: { active: boolean; onOpen: () => void },
): RefCallback<T> {
  const t = useT()
  const { slug } = useParams({ from: "/$slug" })
  const queryClient = useQueryClient()

  const invalidate = () => {
    void queryClient.invalidateQueries({ queryKey: kit.queries.chat.key() })
    void queryClient.invalidateQueries({ queryKey: kit.queries.conversation.inbox().queryKey })
  }

  const muteMutation = useMutation({
    mutationFn: (muted: boolean) => tenantApi.conversation.mute(chat.id, { muted }),
    onSuccess: (res) => {
      notifySuccess(t(res.muted ? "inbox.muted_done" : "inbox.unmuted_done"))
      invalidate()
    },
    onError: (err) => notifyError(err),
  })

  const readMutation = useMutation({
    mutationFn: () => tenantApi.conversation.read(chat.id, { seq: chat.last_seq }),
    onSuccess: () => {
      notifySuccess(t("context_menu.marked_read"))
      invalidate()
    },
    onError: (err) => notifyError(err),
  })

  return useContextMenu<T>(() => {
    const path = `/${slug}/chat/${chat.id}`
    const primary: ContextMenuEntry[] = []
    if (!active) {
      primary.push({
        type: "item",
        id: "chat.open",
        label: t("context_menu.open"),
        icon: icon(IconMailOpened),
        onSelect: onOpen,
      })
    }
    primary.push({
      type: "item",
      id: "chat.open_new_tab",
      label: t("context_menu.open_new_tab"),
      icon: icon(IconExternalLink),
      onSelect: () => openNewTab(path),
    })
    if (chat.unread && chat.last_seq > 0) {
      primary.push({
        type: "item",
        id: "chat.mark_read",
        label: t("context_menu.mark_read"),
        icon: icon(IconCheck),
        onSelect: () => readMutation.mutate(),
      })
    }

    const actions: ContextMenuEntry[] = [
      {
        type: "item",
        id: "chat.mute",
        label: t(chat.muted ? "inbox.unmute" : "inbox.mute"),
        icon: icon(chat.muted ? IconBell : IconBellOff),
        onSelect: () => muteMutation.mutate(!chat.muted),
      },
      {
        type: "item",
        id: "chat.copy_link",
        label: t("context_menu.copy_link"),
        icon: icon(IconLink),
        onSelect: () => copyWithToast(appHref(path), t("common.copied")),
      },
    ]

    return {
      sections: [
        { id: "chat.nav", priority: CONTEXT_MENU_PRIORITY.primary, entries: primary },
        { id: "chat.actions", priority: CONTEXT_MENU_PRIORITY.secondary, entries: actions },
      ],
    }
  })
}

/**
 * useTicketContextMenu 为工单列表项绑定右键菜单：
 * 支持打开、新标签打开、标为已读、状态切换、指派、优先级、静音、复制编号与复制链接。
 */
export function useTicketContextMenu<T extends HTMLElement = HTMLElement>(
  tk: ConversationTicketDTO,
  { active, onOpen }: { active: boolean; onOpen: () => void },
): RefCallback<T> {
  const t = useT()
  const can = useCan()
  const { slug } = useParams({ from: "/$slug" })
  const queryClient = useQueryClient()
  const me = useMe()
  const { list: members } = useMembers()
  const teams = useTeams()

  const invalidate = () => invalidateTicket(queryClient, tk.id)

  const statusMutation = useMutation({
    mutationFn: (status: TicketStatus) => tenantApi.ticket.status(tk.id, { status }),
    onSuccess: invalidate,
    onError: (err) => notifyError(err),
  })
  const assignMutation = useMutation({
    mutationFn: (body: ConversationAssignment) => tenantApi.conversation.assign(tk.id, body),
    onSuccess: () => {
      notifySuccess(t("command.action_assigned"))
      invalidate()
    },
    onError: (err) => notifyError(err),
  })
  const priorityMutation = useMutation({
    mutationFn: (priority: ConversationPriority) => tenantApi.conversation.priority(tk.id, { priority }),
    onSuccess: () => {
      notifySuccess(t("command.action_priority_updated"))
      invalidate()
    },
    onError: (err) => notifyError(err),
  })
  const muteMutation = useMutation({
    mutationFn: (muted: boolean) => tenantApi.conversation.mute(tk.id, { muted }),
    onSuccess: (res) => {
      notifySuccess(t(res.muted ? "inbox.muted_done" : "inbox.unmuted_done"))
      invalidate()
    },
    onError: (err) => notifyError(err),
  })
  const readMutation = useMutation({
    mutationFn: () => tenantApi.conversation.read(tk.id, { seq: tk.last_seq }),
    onSuccess: () => {
      notifySuccess(t("context_menu.marked_read"))
      invalidate()
    },
    onError: (err) => notifyError(err),
  })

  return useContextMenu<T>(() => {
    const path = `/${slug}/tickets/${tk.id}`
    const canReply = can("conversations:reply")
    const canAssign = can("conversations:assign")

    const navEntries: ContextMenuEntry[] = []
    if (!active) {
      navEntries.push({
        type: "item",
        id: "ticket.open",
        label: t("context_menu.open"),
        icon: icon(IconMailOpened),
        onSelect: onOpen,
      })
    }
    navEntries.push({
      type: "item",
      id: "ticket.open_new_tab",
      label: t("context_menu.open_new_tab"),
      icon: icon(IconExternalLink),
      onSelect: () => openNewTab(path),
    })
    if (tk.unread && tk.last_seq > 0) {
      navEntries.push({
        type: "item",
        id: "ticket.mark_read",
        label: t("context_menu.mark_read"),
        icon: icon(IconCheck),
        onSelect: () => readMutation.mutate(),
      })
    }

    const actionEntries: ContextMenuEntry[] = []
    if (canReply) {
      actionEntries.push({
        type: "submenu",
        id: "ticket.status",
        label: t("tickets.status"),
        icon: icon(IconCircleCheck),
        entries: [
          {
            type: "radio-group",
            id: "ticket.status.radio",
            value: tk.status,
            options: TICKET_STATUSES.map((st) => ({ value: st, label: ticketStatusLabel(st, t) })),
            onChange: (value) => {
              if (value !== tk.status) statusMutation.mutate(value as TicketStatus)
            },
          },
        ],
      })
    }

    const assignSub = buildAssignSubmenu({
      t,
      meId: me.data?.id,
      others: canAssign,
      assignee: tk.assignee,
      teamId: tk.team_id,
      members,
      teams,
      onAssign: (body) => assignMutation.mutate(body),
    })
    if (assignSub) actionEntries.push(assignSub)

    if (canReply) {
      actionEntries.push({
        type: "submenu",
        id: "ticket.priority",
        label: t("inbox.priority"),
        icon: icon(IconFlag),
        entries: [
          {
            type: "radio-group",
            id: "ticket.priority.radio",
            value: tk.priority,
            options: [
              { value: "normal", label: t("inbox.priority_normal") },
              { value: "high", label: t("inbox.priority_high") },
            ],
            onChange: (value) => {
              if (value !== tk.priority) priorityMutation.mutate(value as ConversationPriority)
            },
          },
        ],
      })
    }

    actionEntries.push({
      type: "item",
      id: "ticket.mute",
      label: t(tk.muted ? "inbox.unmute" : "inbox.mute"),
      icon: icon(tk.muted ? IconBell : IconBellOff),
      onSelect: () => muteMutation.mutate(!tk.muted),
    })

    const extraEntries: ContextMenuEntry[] = [
      {
        type: "item",
        id: "ticket.copy_number",
        label: t("context_menu.copy_number"),
        icon: icon(IconHash),
        onSelect: () => copyWithToast(`#${tk.number}`, t("common.copied")),
      },
      {
        type: "item",
        id: "ticket.copy_link",
        label: t("context_menu.copy_link"),
        icon: icon(IconLink),
        onSelect: () => copyWithToast(appHref(path), t("common.copied")),
      },
    ]

    return {
      sections: [
        { id: "ticket.nav", priority: CONTEXT_MENU_PRIORITY.primary, entries: navEntries },
        { id: "ticket.actions", priority: CONTEXT_MENU_PRIORITY.primary + 1, entries: actionEntries },
        { id: "ticket.extra", priority: CONTEXT_MENU_PRIORITY.secondary, entries: extraEntries },
      ],
    }
  })
}

/**
 * useContactContextMenu 为联系人列表项绑定右键菜单：
 * 支持打开详情、新标签打开、复制姓名/邮箱/电话/链接以及拉黑/解除拉黑。
 */
export function useContactContextMenu<T extends HTMLElement = HTMLElement>(
  contact: ContactDTO,
  { active, onOpen }: { active: boolean; onOpen: () => void },
): RefCallback<T> {
  const t = useT()
  const can = useCan()
  const { slug } = useParams({ from: "/$slug" })
  const queryClient = useQueryClient()

  const invalidate = () => {
    void queryClient.invalidateQueries({ queryKey: kit.queries.contact.key() })
  }

  const blockMutation = useMutation({
    mutationFn: () => tenantApi.contact.block(contact.id, {}),
    onSuccess: () => {
      notifySuccess(t("contacts.blocked_done"))
      invalidate()
    },
    onError: (err) => notifyError(err),
  })
  const unblockMutation = useMutation({
    mutationFn: () => tenantApi.contact.unblock(contact.id),
    onSuccess: () => {
      notifySuccess(t("contacts.unblocked_done"))
      invalidate()
    },
    onError: (err) => notifyError(err),
  })

  return useContextMenu<T>(() => {
    const path = `/${slug}/contacts/${contact.id}`
    const displayName = contactDisplayName(contact, t)

    const navEntries: ContextMenuEntry[] = []
    if (!active) {
      navEntries.push({
        type: "item",
        id: "contact.open",
        label: t("context_menu.open"),
        icon: icon(IconUser),
        onSelect: onOpen,
      })
    }
    navEntries.push({
      type: "item",
      id: "contact.open_new_tab",
      label: t("context_menu.open_new_tab"),
      icon: icon(IconExternalLink),
      onSelect: () => openNewTab(path),
    })

    const copyEntries: ContextMenuEntry[] = [
      {
        type: "item",
        id: "contact.copy_name",
        label: t("context_menu.copy_name"),
        icon: icon(IconCopy),
        onSelect: () => copyWithToast(displayName, t("common.copied")),
      },
    ]
    if (contact.email) {
      copyEntries.push({
        type: "item",
        id: "contact.copy_email",
        label: t("context_menu.copy_email"),
        icon: icon(IconMail),
        onSelect: () => copyWithToast(contact.email, t("common.copied")),
      })
    }
    if (contact.number) {
      copyEntries.push({
        type: "item",
        id: "contact.copy_number",
        label: t("context_menu.copy_number"),
        icon: icon(IconHash),
        onSelect: () => copyWithToast(`#${contact.number}`, t("common.copied")),
      })
    }
    copyEntries.push({
      type: "item",
      id: "contact.copy_link",
      label: t("context_menu.copy_link"),
      icon: icon(IconLink),
      onSelect: () => copyWithToast(appHref(path), t("common.copied")),
    })

    const manageEntries: ContextMenuEntry[] = []
    if (can("contacts:write")) {
      if (contact.blocked_at) {
        manageEntries.push({
          type: "item",
          id: "contact.unblock",
          label: t("contacts.unblock"),
          icon: icon(IconShieldCheck),
          onSelect: () => {
            void confirm({
              title: t("contacts.unblock_confirm", { name: displayName }),
              message: t("contacts.unblock_message"),
              confirmLabel: t("contacts.unblock"),
            }).then((ok) => {
              if (ok) unblockMutation.mutate()
            })
          },
        })
      } else {
        manageEntries.push({
          type: "item",
          id: "contact.block",
          label: t("contacts.block"),
          icon: icon(IconBan),
          danger: true,
          onSelect: () => {
            void confirm({
              title: t("contacts.block_confirm_title"),
              message: t("contacts.block_desc"),
              danger: true,
              confirmLabel: t("contacts.block"),
            }).then((ok) => {
              if (ok) blockMutation.mutate()
            })
          },
        })
      }
    }

    return {
      sections: [
        { id: "contact.nav", priority: CONTEXT_MENU_PRIORITY.primary, entries: navEntries },
        { id: "contact.copy", priority: CONTEXT_MENU_PRIORITY.secondary, entries: copyEntries },
        { id: "contact.manage", priority: CONTEXT_MENU_PRIORITY.secondary + 1, entries: manageEntries },
      ],
    }
  })
}
