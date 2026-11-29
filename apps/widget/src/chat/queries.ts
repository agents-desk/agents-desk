import type {
  ConversationContactTicketDetailDTO,
  ConversationContactTicketDTO,
  ConversationContactTimelineDTO,
} from "@agents-desk/client/widget"
import { useQuery, useQueryClient } from "@tanstack/react-query"
import { useCallback, useRef, useState, useSyncExternalStore } from "react"
import { authed, widgetApi } from "../api"
import { i18n } from "../i18n"
import { useIdentity } from "../realtime"

// 聊天窗口的查询。键都以 ["widget", 联系人] 开头：实时推送让 ["widget", contact.id] 整组失效；
// 换了身份（登录、退出）时键随之变化，不会看到上一个人的数据。

/** TIMELINE_PAGE_SIZE 是首次加载和向上翻页时每页读取的消息数。 */
const TIMELINE_PAGE_SIZE = 50

/** TIMELINE_REFRESH_LIMIT 是收到实时推送后刷新最新时间线窗口的条数上限，与服务端 timeline 接口的 maximum=100 对齐。 */
const TIMELINE_REFRESH_LIMIT = 100

/** mergeOlderItems 将更早的历史消息拼到当前列表头部并按 ID 去重。 */
function mergeOlderItems<T extends { id: string }>(older: T[], current: T[]): T[] {
  if (older.length === 0) return current
  if (current.length === 0) return older
  const seen = new Set(older.map((it) => it.id))
  return [...older, ...current.filter((it) => !seen.has(it.id))]
}

/**
 * reconcileLatestWindow 用服务端最新一页权威结果覆盖缓存尾部区间：
 *   - 保留早于本页最早消息的历史缓存；
 *   - 尾部区间内已编辑的消息原地更新，已删除的消息立即移除，新到达的消息追加在末尾。
 */
function reconcileLatestWindow<T extends { id: string; created_at: string }>(prev: T[], latest: T[], hasMore: boolean): T[] {
  if (!hasMore || latest.length === 0) {
    return latest
  }
  const cutoff = latest[0]
  const latestIds = new Set(latest.map((it) => it.id))
  const preservedHead = prev.filter(
    (it) => !latestIds.has(it.id) && (it.created_at < cutoff.created_at || (it.created_at === cutoff.created_at && it.id < cutoff.id)),
  )
  return [...preservedHead, ...latest]
}

/** useConfig 读取聊天插件按当前访客语言解析后的公开设置：对外标题、问候语、主题色、可选语言与商务配置。 */
export function useConfig() {
  const requestedLang = useSyncExternalStore(i18n.subscribe, i18n.requestedLanguage, i18n.requestedLanguage)
  return useQuery({
    queryKey: ["widget", "config", requestedLang],
    queryFn: () => widgetApi.widget.config({ lang: requestedLang }).then((r) => r.body),
    staleTime: 5 * 60_000,
    placeholderData: (prev) => prev,
  })
}

/**
 * useTimeline 读取客户跨会话的连续时间线。
 * 首次加载最近一页；推送或重连刷新时拉取最新权威窗口并覆盖尾部区间，确保新消息、编辑更新与删除移除都能实时同步。
 * 返回的 loadOlder 用于向上翻页加载更早的历史消息并保留当前已读列表。
 */
export function useTimeline() {
  const { contact } = useIdentity()
  const queryClient = useQueryClient()
  const key = ["widget", contact?.id, "timeline"] as const
  const [loadingOlder, setLoadingOlder] = useState(false)
  const loadingOlderRef = useRef(false)

  const query = useQuery<ConversationContactTimelineDTO>({
    queryKey: key,
    queryFn: async () => {
      const prev = queryClient.getQueryData<ConversationContactTimelineDTO>(key)
      const limit = prev ? Math.min(TIMELINE_REFRESH_LIMIT, Math.max(TIMELINE_PAGE_SIZE, prev.items.length)) : TIMELINE_PAGE_SIZE
      const fresh = await authed(() => widgetApi.timeline.get({ limit }))
      if (!prev) {
        return fresh
      }
      return {
        items: reconcileLatestWindow(prev.items, fresh.items, fresh.has_more),
        conversations: { ...prev.conversations, ...fresh.conversations },
        latest_conversation: fresh.latest_conversation,
        unread: fresh.unread,
        has_more: prev.has_more && fresh.has_more,
      }
    },
    enabled: !!contact,
  })

  // loadOlder 按当前最早一条消息的 ID 向上加载更早历史并拼在列表头部，返回本次是否加载到了消息。
  const loadOlder = useCallback(async (): Promise<boolean> => {
    if (!contact || loadingOlderRef.current) return false
    const snapshot = queryClient.getQueryData<ConversationContactTimelineDTO>(key)
    const before = snapshot?.items[0]?.id
    if (!snapshot || !snapshot.has_more || !before) return false
    loadingOlderRef.current = true
    setLoadingOlder(true)
    try {
      const older = await authed(() => widgetApi.timeline.get({ before, limit: TIMELINE_PAGE_SIZE }))
      queryClient.setQueryData<ConversationContactTimelineDTO>(key, (cur) => {
        if (!cur) return older
        return {
          items: mergeOlderItems(older.items, cur.items),
          conversations: { ...older.conversations, ...cur.conversations },
          latest_conversation: cur.latest_conversation,
          unread: cur.unread,
          has_more: older.has_more,
        }
      })
      return older.items.length > 0
    } finally {
      loadingOlderRef.current = false
      setLoadingOlder(false)
    }
  }, [contact, queryClient])

  return { ...query, loadOlder, loadingOlder }
}

/** useTickets 读取客户在工作区中关联到的客户可见工单列表。 */
export function useTickets() {
  const { contact } = useIdentity()
  return useQuery<ConversationContactTicketDTO[]>({
    queryKey: ["widget", contact?.id, "tickets"],
    queryFn: () => authed(() => widgetApi.ticket.list()),
    enabled: !!contact,
  })
}

/** useTicket 读取客户可见的单张工单详情及其公开进度列表。 */
export function useTicket(id: string) {
  const { contact } = useIdentity()
  return useQuery<ConversationContactTicketDetailDTO>({
    queryKey: ["widget", contact?.id, "ticket", id],
    queryFn: () => authed(() => widgetApi.ticket.get(id)),
    enabled: !!contact && !!id,
  })
}
