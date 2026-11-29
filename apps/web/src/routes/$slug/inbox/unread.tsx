import type { ConversationKind } from "@agents-desk/client/tenant"
import { Box } from "@mantine/core"
import { createFileRoute, Outlet, useNavigate, useParams } from "@tanstack/react-router"
import { Pane, preloadQueries, useNarrow } from "@go-tenon/ui"
import { useCallback } from "react"
import { UnreadList, unreadListQuery } from "../../../inbox/UnreadList"
import { NARROW_QUERY } from "../../../layout"

// 收件箱的统一“未读”视图：/inbox/unread，聚合导致最左侧图标栏红标的全部未读会话（客服、@我、工单、内部聊天与商务沟通），
// 点击任意一条在右侧就地打开对应详情视图，支持逐条清零与一键全部标为已读。
export const Route = createFileRoute("/$slug/inbox/unread")({
  staticData: { title: "inbox.box_unread", menu: false },
  loader: ({ context }) => preloadQueries(context.app.queryClient, [unreadListQuery()]),
  component: UnreadLayout,
})

function UnreadLayout() {
  const { slug } = Route.useParams()
  const { id } = useParams({ strict: false }) as { id?: string }
  const navigate = useNavigate()
  const narrow = useNarrow(NARROW_QUERY)

  const open = useCallback(
    (nextId: string, kind: ConversationKind) => {
      void navigate({
        to: "/$slug/inbox/unread/$id",
        params: { slug, id: nextId },
        search: { kind },
      })
    },
    [navigate, slug],
  )

  return (
    <Box style={{ display: "flex", height: "100%" }}>
      {(!narrow || !id) && (
        <Pane
          width={narrow ? "100%" : undefined}
          border={narrow ? "none" : "right"}
          resizable={!narrow && { storageKey: "unread-list", defaultWidth: 320, min: 260, max: 420, side: "right" }}
        >
          <UnreadList openId={id} open={open} />
        </Pane>
      )}
      {(!narrow || id) && (
        <Box style={{ flex: 1, minWidth: 0, display: "flex" }}>
          <Outlet />
        </Box>
      )}
    </Box>
  )
}
