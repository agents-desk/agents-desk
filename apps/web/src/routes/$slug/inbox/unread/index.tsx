import { useQuery } from "@tanstack/react-query"
import { createFileRoute } from "@tanstack/react-router"
import { IconBell, IconChecks } from "@tabler/icons-react"
import { EmptyState, useT } from "@go-tenon/ui"
import { kit } from "../../../../api"

// 尚未选中未读会话时的右侧空态：无未读时展示“全部已读”提示，有未读时引导从左侧点选。
export const Route = createFileRoute("/$slug/inbox/unread/")({ component: NoUnreadSelected })

function NoUnreadSelected() {
  const t = useT()
  const inbox = useQuery(kit.queries.conversation.inbox())
  const allClear = (inbox.data?.unread ?? 0) === 0
  return (
    <EmptyState
      fill
      icon={allClear ? <IconChecks size={24} stroke={1.6} /> : <IconBell size={24} stroke={1.6} />}
      title={t(allClear ? "inbox.unread_empty" : "inbox.unread_pick")}
      description={t(allClear ? "inbox.unread_empty_hint" : "inbox.unread_pick_hint")}
    />
  )
}
