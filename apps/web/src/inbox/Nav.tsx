import type { ConversationSummary, ConversationViewSummary } from "@agents-desk/client/tenant"
import { ActionIcon, Badge, Group, Menu, NavLink, Text, Tooltip } from "@mantine/core"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import {
  IconAlertOctagon,
  IconArrowForwardUp,
  IconAt,
  IconClockCheck,
  IconDots,
  IconFilter,
  IconInbox,
  IconListDetails,
  IconPencil,
  IconPlus,
  IconRobot,
  IconTrash,
  IconUserQuestion,
  IconUsers,
  IconUsersGroup,
} from "@tabler/icons-react"
import { confirm, CONTEXT_MENU_PRIORITY, type ContextMenuEntry, Fill, MenuBadge, notifyError, notifySuccess, RailSection, useContextMenu, useT } from "@go-tenon/ui"
import { type ReactNode, useEffect, useState } from "react"
import { kit, tenantApi } from "../api"
import { useAiWorkspaceEnabled } from "../components/ai-placeholders"
import { type Thresholds, useThresholds } from "./data"
import { waitColor, waitLevel } from "./format"
import type { InboxSearch } from "./search"
import { ViewModal } from "./ViewModal"

/** useNow 返回现在的时间，每 30 秒更新一次：等待时长随之变化。 */
export function useNow(): number {
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    const timer = setInterval(() => setNow(Date.now()), 30_000)
    return () => clearInterval(timer)
  }, [])
  return now
}

/** Count 是收件箱列表中一项的数量：等得最久的会话超过时限时，数字用等待时长的颜色；hasUnread 为 true 时附克制小红点提示有未读。 */
function Count({ s, now, th, hasUnread }: { s?: ConversationSummary; now: number; th?: Thresholds; hasUnread?: boolean }): ReactNode {
  if (!s && !hasUnread) return null
  const color = s?.oldest_waiting_since ? waitColor[waitLevel(s.oldest_waiting_since, now, th)] : undefined
  const num = s && s.count > 0 ? <MenuBadge value={s.count} variant="muted" color={color} /> : null
  if (!hasUnread) return num
  return (
    <Group gap={6} wrap="nowrap">
      <MenuBadge value={true} />
      {num}
    </Group>
  )
}

/**
 * InboxNav 是收件箱模块（服务型会话）的二级导航：
 * 主区（nav 插槽）展示我的、@我、未指派、全部、AI 接待、团队收件箱与已保存视图；
 * 底部固定区（nav-footer 插槽）弱化展示垃圾会话治理入口。
 */
export function InboxNav({
  search,
  onSelect,
}: {
  search: InboxSearch
  onSelect: (patch: Partial<InboxSearch>) => void
}): ReactNode {
  const t = useT()
  const now = useNow()
  const th = useThresholds()
  const queryClient = useQueryClient()
  const inbox = useQuery(kit.queries.conversation.inbox())
  const d = inbox.data

  const [modalOpen, setModalOpen] = useState(false)
  const [editing, setEditing] = useState<ConversationViewSummary | undefined>()

  const remove = useMutation({
    mutationFn: (id: string) => tenantApi.view.delete(id),
    onSuccess: (_res, id) => {
      notifySuccess(t("views.deleted"))
      void queryClient.invalidateQueries({ queryKey: kit.queries.conversation.key() })
      void queryClient.invalidateQueries({ queryKey: kit.queries.view.key() })
      if (search.view === id) {
        onSelect({ view: undefined, filter: undefined, box: "mine", team: undefined })
      }
    },
    onError: (err) => notifyError(err),
  })

  const handleDelete = async (v: ConversationViewSummary) => {
    const ok = await confirm({
      title: t("views.delete_confirm", { name: v.name }),
      message: t(v.scope === "shared" ? "views.delete_message_shared" : "views.delete_message_personal"),
      danger: true,
      confirmLabel: t("views.delete"),
    })
    if (ok) remove.mutate(v.id)
  }

  const openCreateView = () => {
    setEditing(undefined)
    setModalOpen(true)
  }

  const openEditView = (v: ConversationViewSummary) => {
    setEditing(v)
    setModalOpen(true)
  }

  const item = (box: InboxSearch["box"], label: string, icon: ReactNode, s?: ConversationSummary, hasUnread?: boolean) => (
    <NavLink
      key={box}
      label={label}
      leftSection={icon}
      rightSection={
        box === "mentions" ? (
          <MenuBadge value={s && s.count > 0 ? s.count : undefined} max={99} />
        ) : (
          <Count s={s} now={now} th={th} hasUnread={hasUnread} />
        )
      }
      active={search.box === box && !search.team && !search.view}
      onClick={() => onSelect({ box, team: undefined, view: undefined, filter: undefined })}
    />
  )

  const views = d?.views ?? []
  const aiEnabled = useAiWorkspaceEnabled()

  return (
    <>
      <Fill name="nav">
        {item("mine", t("inbox.box_mine"), <IconInbox size={16} stroke={1.6} />, d?.mine, (d?.mine_unread ?? 0) > 0)}
        {item("mentions", t("inbox.box_mentions"), <IconAt size={16} stroke={1.6} />, d?.mentions)}
        {item("unassigned", t("inbox.box_unassigned"), <IconUserQuestion size={16} stroke={1.6} />, d?.unassigned)}
        {item("all", t("inbox.box_all"), <IconListDetails size={16} stroke={1.6} />, d?.all)}

        {aiEnabled && (
          <RailSection
            title={t("inbox.ai_section")}
            collapsible
            storeKey="inbox-ai-reception"
            action={
              <Badge size="xs" variant="light" color="brand" style={{ textTransform: "none", lineHeight: 1.2 }}>
                {t("ai_placeholder.coming_soon")}
              </Badge>
            }
          >
            <NavLink disabled label={t("inbox.ai_handling")} leftSection={<IconRobot size={16} stroke={1.6} />} />
            <NavLink disabled label={t("inbox.ai_pending_approval")} leftSection={<IconClockCheck size={16} stroke={1.6} />} />
            <NavLink disabled label={t("inbox.ai_escalated")} leftSection={<IconArrowForwardUp size={16} stroke={1.6} />} />
          </RailSection>
        )}

        {(d?.teams.length ?? 0) > 0 && (
          <RailSection title={t("inbox.teams")} collapsible storeKey="inbox-teams">
            {d?.teams.map((team) => {
              const active = search.team === team.id && !search.view
              return (
                <NavLink
                  key={team.id}
                  label={team.name}
                  leftSection={<IconUsersGroup size={16} stroke={1.6} />}
                  rightSection={<Count s={team} now={now} th={th} />}
                  active={active}
                  onClick={() => onSelect({ box: "all", team: team.id, view: undefined, filter: undefined })}
                />
              )
            })}
          </RailSection>
        )}

        <RailSection
          title={t("views.section")}
          collapsible
          storeKey="inbox-views"
          action={
            <Tooltip label={t("views.create")} openDelay={300}>
              <ActionIcon size="xs" variant="subtle" color="gray" aria-label={t("views.create")} onClick={openCreateView}>
                <IconPlus size={14} stroke={1.6} />
              </ActionIcon>
            </Tooltip>
          }
        >
          {views.length === 0 ? (
            <Text size="xs" c="dimmed" px={10} py={4}>
              {t("views.empty")}
            </Text>
          ) : (
            views.map((v) => (
              <SavedViewNavRow
                key={v.id}
                v={v}
                active={search.view === v.id}
                now={now}
                th={th}
                onSelect={() =>
                  onSelect({
                    box: "all",
                    team: undefined,
                    view: v.id,
                    filter: undefined,
                    tag: undefined,
                    sort: v.config.sort ?? "waiting",
                  })
                }
                onEdit={() => openEditView(v)}
                onDelete={() => void handleDelete(v)}
              />
            ))
          )}
        </RailSection>
      </Fill>

      <Fill name="nav-footer">
        <NavLink
          className="inbox-nav-footer-link"
          label={t("inbox.box_spam")}
          leftSection={<IconAlertOctagon size={16} stroke={1.6} />}
          rightSection={<MenuBadge value={d?.spam && d.spam > 0 ? d.spam : undefined} variant="muted" />}
          active={search.box === "spam" && !search.team && !search.view}
          onClick={() => onSelect({ box: "spam", team: undefined, view: undefined, filter: undefined })}
        />
      </Fill>

      <ViewModal
        opened={modalOpen}
        onClose={() => setModalOpen(false)}
        editing={editing}
        onSaved={(saved) =>
          onSelect({
            box: "all",
            team: undefined,
            view: saved.id,
            filter: undefined,
            tag: undefined,
            sort: saved.config.sort ?? "waiting",
          })
        }
      />
    </>
  )
}

/** SavedViewNavRow 是侧栏的自定义视图项，支持右键打开、编辑与删除。 */
function SavedViewNavRow({
  v,
  active,
  now,
  th,
  onSelect,
  onEdit,
  onDelete,
}: {
  v: ConversationViewSummary
  active: boolean
  now: number
  th?: Thresholds
  onSelect: () => void
  onEdit: () => void
  onDelete: () => void
}): ReactNode {
  const t = useT()
  const menuRef = useContextMenu<HTMLDivElement>(() => {
    const entries: ContextMenuEntry[] = []
    if (!active) {
      entries.push({
        type: "item",
        id: "view.open",
        label: t("context_menu.open"),
        icon: v.scope === "shared" ? <IconUsers size={15} stroke={1.6} /> : <IconFilter size={15} stroke={1.6} />,
        onSelect,
      })
    }
    if (v.editable) {
      entries.push(
        {
          type: "item",
          id: "view.edit",
          label: t("views.edit"),
          icon: <IconPencil size={15} stroke={1.6} />,
          onSelect: onEdit,
        },
        {
          type: "item",
          id: "view.delete",
          label: t("views.delete"),
          icon: <IconTrash size={15} stroke={1.6} />,
          danger: true,
          onSelect: onDelete,
        },
      )
    }
    if (entries.length === 0) return null
    return {
      primitives: false,
      sections: [{ id: "view", priority: CONTEXT_MENU_PRIORITY.primary, entries }],
    }
  })

  return (
    <div ref={menuRef} className="inbox-view-row" data-editable={v.editable || undefined}>
      <NavLink
        label={v.name}
        leftSection={v.scope === "shared" ? <IconUsers size={16} stroke={1.6} /> : <IconFilter size={16} stroke={1.6} />}
        rightSection={
          <span className="inbox-view-count">
            <Count s={v} now={now} th={th} />
          </span>
        }
        active={active}
        onClick={onSelect}
      />
      {v.editable && (
        <div className="inbox-view-actions">
          <Menu position="bottom-end" withinPortal>
            <Menu.Target>
              <ActionIcon
                size="xs"
                variant="subtle"
                color="gray"
                aria-label={t("views.more_actions")}
                onClick={(e) => e.stopPropagation()}
              >
                <IconDots size={14} />
              </ActionIcon>
            </Menu.Target>
            <Menu.Dropdown>
              <Menu.Item leftSection={<IconPencil size={14} />} onClick={onEdit}>
                {t("views.edit")}
              </Menu.Item>
              <Menu.Item leftSection={<IconTrash size={14} />} color="red" onClick={onDelete}>
                {t("views.delete")}
              </Menu.Item>
            </Menu.Dropdown>
          </Menu>
        </div>
      )}
    </div>
  )
}
