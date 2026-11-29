import { Group, NavLink } from "@mantine/core"
import { useQuery } from "@tanstack/react-query"
import { IconCategory, IconListDetails, IconTicket, IconUserQuestion, IconUsersGroup } from "@tabler/icons-react"
import { Fill, MenuBadge, RailSection, useT } from "@go-tenon/ui"
import type { ReactNode } from "react"
import { kit } from "../api"
import type { TicketBox, TicketSearch } from "./search"

/**
 * TicketsNav 是工单模块的二级导航（nav 插槽）：
 * 顶部列出我的工单、未指派、全部工单（附未读红点与未解决数），
 * 下方依次展示工单类型（有配置或仍有未解决工单时显示）与团队收件箱（各有未解决工单数）。
 */
export function TicketsNav({
  search,
  onSelect,
}: {
  search: TicketSearch
  onSelect: (patch: Partial<TicketSearch>) => void
}): ReactNode {
  const t = useT()
  const summary = useQuery(kit.queries.ticket.summary())
  const d = summary.data

  const unread = d?.unread ?? 0
  const mineUnread = d?.mine_unread ?? 0
  const otherUnread = unread > mineUnread
  const isTypeNav = search.box === "all" && !search.team && Boolean(search.type)
  const isTeamNav = search.box === "all" && Boolean(search.team)

  const boxItem = (box: TicketBox, label: string, icon: ReactNode, count?: number, hasUnread?: boolean) => (
    <NavLink
      key={box}
      label={label}
      leftSection={icon}
      rightSection={
        hasUnread ? (
          <Group gap={6} wrap="nowrap">
            <MenuBadge value={true} />
            <MenuBadge value={count && count > 0 ? count : undefined} variant="muted" />
          </Group>
        ) : (
          <MenuBadge value={count && count > 0 ? count : undefined} variant="muted" />
        )
      }
      active={!isTeamNav && !isTypeNav && search.box === box}
      onClick={() => onSelect({ box, team: undefined, type: undefined })}
    />
  )

  return (
    <Fill name="nav">
      {boxItem("mine", t("tickets.box_mine"), <IconTicket size={16} stroke={1.6} />, d?.mine, mineUnread > 0)}
      {boxItem("unassigned", t("tickets.box_unassigned"), <IconUserQuestion size={16} stroke={1.6} />, d?.unassigned)}
      {boxItem("all", t("tickets.box_all"), <IconListDetails size={16} stroke={1.6} />, d?.all, otherUnread)}

      {(d?.types.length ?? 0) > 0 && (
        <RailSection title={t("tickets.types_section")} collapsible storeKey="tickets-types">
          {d?.types.map((tp) => (
            <NavLink
              key={tp.id}
              label={tp.name}
              leftSection={<IconCategory size={16} stroke={1.6} />}
              rightSection={<MenuBadge value={tp.count > 0 ? tp.count : undefined} variant="muted" />}
              active={isTypeNav && search.type === tp.id}
              onClick={() => onSelect({ box: "all", team: undefined, type: tp.id })}
            />
          ))}
        </RailSection>
      )}

      {(d?.teams.length ?? 0) > 0 && (
        <RailSection title={t("tickets.teams_section")} collapsible storeKey="tickets-teams">
          {d?.teams.map((team) => (
            <NavLink
              key={team.id}
              label={team.name}
              leftSection={<IconUsersGroup size={16} stroke={1.6} />}
              rightSection={<MenuBadge value={team.count > 0 ? team.count : undefined} variant="muted" />}
              active={isTeamNav && search.team === team.id}
              onClick={() => onSelect({ box: "all", team: team.id, type: undefined })}
            />
          ))}
        </RailSection>
      )}
    </Fill>
  )
}
