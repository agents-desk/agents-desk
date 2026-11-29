import { Box } from "@mantine/core"
import { createFileRoute, Outlet, useNavigate, useParams } from "@tanstack/react-router"
import { Pane, preloadQueries, useNarrow } from "@go-tenon/ui"
import { useCallback, useState } from "react"
import { NARROW_QUERY } from "../../layout"
import { CreateTicketModal } from "../../tickets/CreateTicketModal"
import { TicketList } from "../../tickets/List"
import { ticketListQuery } from "../../tickets/meta"
import { TicketsNav } from "../../tickets/Nav"
import { type TicketSearch, validateTicketSearch } from "../../tickets/search"

// 工单模块：一级图标栏第 3 位，铺满内容区（fullBleed）。
// 左侧由 TicketsNav 提供二级导航（我的工单、未指派、全部工单、工单类型、团队收件箱），右侧是工单列表与工单详情（子路由 $id）。
export const Route = createFileRoute("/$slug/tickets")({
  staticData: { title: "nav.tickets", icon: "ticket", order: 3, permission: "conversations:read", fullBleed: true },
  validateSearch: validateTicketSearch,
  loaderDeps: ({ search }) => search,
  loader: ({ context, deps }) => preloadQueries(context.app.queryClient, [ticketListQuery(deps)]),
  component: TicketsLayout,
})

function TicketsLayout() {
  const search = Route.useSearch()
  const { slug } = Route.useParams()
  const { id } = useParams({ strict: false }) as { id?: string }
  const navigate = useNavigate()
  const narrow = useNarrow(NARROW_QUERY)
  const [createOpen, setCreateOpen] = useState(false)

  const go = (patch: Partial<TicketSearch>) => {
    const next = { ...search, ...patch }
    void (id
      ? navigate({ to: "/$slug/tickets/$id", params: { slug, id }, search: next })
      : navigate({ to: "/$slug/tickets", params: { slug }, search: next }))
  }

  const open = useCallback(
    (nextId: string) =>
      void navigate({
        to: "/$slug/tickets/$id",
        params: { slug, id: nextId },
        search,
      }),
    [navigate, search, slug],
  )

  return (
    <>
      <TicketsNav search={search} onSelect={go} />
      <Box style={{ display: "flex", height: "100%" }}>
        {(!narrow || !id) && (
          <Pane
            width={narrow ? "100%" : undefined}
            border={narrow ? "none" : "right"}
            resizable={!narrow && { storageKey: "tickets-list", defaultWidth: 320, min: 260, max: 420, side: "right" }}
          >
            <TicketList search={search} openId={id} go={go} open={open} onCreate={() => setCreateOpen(true)} />
          </Pane>
        )}
        {(!narrow || id) && (
          <Box style={{ flex: 1, minWidth: 0, display: "flex" }}>
            <Outlet />
          </Box>
        )}
      </Box>
      <CreateTicketModal opened={createOpen} onClose={() => setCreateOpen(false)} onCreated={(created) => open(created.id)} />
    </>
  )
}
