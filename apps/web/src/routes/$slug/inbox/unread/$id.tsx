import type { ConversationKind } from "@agents-desk/client/tenant"
import { Box } from "@mantine/core"
import { useQuery } from "@tanstack/react-query"
import { createFileRoute, getRouteApi, useNavigate } from "@tanstack/react-router"
import { EmptyState, PaneHeader, preloadQueries, useNarrow, useT } from "@go-tenon/ui"
import { kit } from "../../../../api"
import { ChatView } from "../../../../chat/ChatView"
import { chatQueries } from "../../../../chat/data"
import { ConversationView } from "../../../../inbox/Conversation"
import { conversationQueries } from "../../../../inbox/data"
import { NARROW_QUERY } from "../../../../layout"
import { TicketView } from "../../../../tickets/TicketView"
import { ticketQueries } from "../../../../tickets/meta"

/** UnreadItemSearch 携带目标会话的类型，便于直达对应视图与预取；直接访问未带 kind 时回退查询会话类型。 */
export interface UnreadItemSearch {
  kind?: ConversationKind
}

const kinds: ConversationKind[] = ["service", "ticket", "chat"]

export const Route = createFileRoute("/$slug/inbox/unread/$id")({
  validateSearch: (raw: Record<string, unknown>): UnreadItemSearch => {
    const kind = typeof raw.kind === "string" && kinds.includes(raw.kind as ConversationKind) ? (raw.kind as ConversationKind) : undefined
    return { kind }
  },
  loaderDeps: ({ search }) => ({ kind: search.kind }),
  loader: ({ context, params, deps }) => {
    const qc = context.app.queryClient
    if (deps.kind === "chat") return preloadQueries(qc, chatQueries(qc, params.id))
    if (deps.kind === "ticket") return preloadQueries(qc, ticketQueries(qc, params.id))
    return preloadQueries(qc, conversationQueries(qc, params.id))
  },
  component: OpenUnreadItem,
})

const tenantRoute = getRouteApi("/$slug")

function OpenUnreadItem() {
  const { slug, id } = Route.useParams()
  const { kind } = Route.useSearch()
  const tenant = tenantRoute.useLoaderData()
  const navigate = useNavigate()
  const narrow = useNarrow(NARROW_QUERY)
  const t = useT()

  const fallback = useQuery({ ...kit.queries.conversation.get(id), enabled: !kind })
  const resolvedKind = kind ?? fallback.data?.kind
  const back = () => void navigate({ to: "/$slug/inbox/unread", params: { slug } })

  if (!resolvedKind) {
    if (fallback.isError) {
      return (
        <Box style={{ flex: 1, minWidth: 0, display: "flex", flexDirection: "column" }}>
          {narrow && <PaneHeader back={back} />}
          <EmptyState fill title={t("inbox.not_found")} />
        </Box>
      )
    }
    return null
  }

  if (resolvedKind === "chat") {
    return (
      <ChatView
        key={id}
        id={id}
        tenantId={tenant.id}
        back={back}
        onOpenChat={(nextId) =>
          void navigate({
            to: "/$slug/inbox/chat/$id",
            params: { slug, id: nextId },
            search: { scope: undefined, filter: undefined, channel: undefined },
          })
        }
      />
    )
  }

  if (resolvedKind === "ticket") {
    return <TicketView key={id} id={id} tenantId={tenant.id} back={back} />
  }

  return (
    <ConversationView
      key={id}
      id={id}
      tenantId={tenant.id}
      open={(nextId) =>
        void navigate({
          to: "/$slug/inbox/$id",
          params: { slug, id: nextId },
          search: { box: "all", status: "open", sort: "waiting" },
        })
      }
      back={back}
    />
  )
}
