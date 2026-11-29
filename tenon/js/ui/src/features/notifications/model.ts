// 通知：未读数、列表、标记已读，实时更新。接口由应用定义（见通知一章），这里通过 NotificationsSource 调用它们。
// 外观（通知铃铛）只负责渲染。

import { sleep } from "@go-tenon/client"
import { useInfiniteQuery, useQueryClient } from "@tanstack/react-query"
import { useCallback, useEffect, useMemo, useRef, useState } from "react"
import { useSessionScopeKey, useSignedIn } from "../../app/app"
import { checkNewVersion } from "../../app/version"

/** 一条通知：title 是服务端按语言生成的文案。 */
export interface NotificationItem {
  id: string
  title: string
  body?: string
  read: boolean
  created_at: string
  /** 点击后打开的页面，应用内的地址。 */
  href?: string
}

/** 读取和修改通知的接口，通常是生成的客户端的几个方法。 */
export interface NotificationsSource {
  /** 一页通知，从新到旧；before 是上一页最后一条的 ID。 */
  list(before?: string): Promise<NotificationItem[]>
  markRead(ids: string[]): Promise<unknown>
  markAllRead(): Promise<unknown>
  /**
   * 未读数的事件流：连接时推送一次，之后每次变化推送（事件 badge，数据 { unread }）。断开时自动重连。
   * 通常是生成的客户端的事件流方法，例如 (o) => api.notification.inbox(o)。
   */
  badge?: (options: { signal?: AbortSignal }) => AsyncIterable<{ event: string; data: { unread: number } }>
  /** 没有事件流时，定期读取未读数。 */
  unread?: () => Promise<number>
  /** 一页的条数，用来判断是否还有下一页，默认 50（与服务端的默认值相同）。 */
  pageSize?: number
  /** 定期读取未读数的间隔，默认 60 秒。 */
  pollInterval?: number
}

/** useNotifications 的返回值。 */
export interface Notifications {
  unread: number
  items: NotificationItem[]
  loading: boolean
  hasMore: boolean
  loadMore(): void
  /** 标记一条通知已读（先在界面上标记，再调用接口）。 */
  markRead(id: string): Promise<void>
  markAllRead(): Promise<void>
}

/** 通知的模型：未读数随事件流（或定期读取）更新，未读数变化时重新读取列表。 */
export function useNotifications(source: NotificationsSource): Notifications {
  const queryClient = useQueryClient()
  const signedIn = useSignedIn()
  const scopeKey = useSessionScopeKey()
  const key = useMemo(() => ["tenon", "notifications", scopeKey], [scopeKey])
  const pageSize = source.pageSize ?? 50
  const [unread, setUnread] = useState(0)
  const unreadRef = useRef(unread)
  unreadRef.current = unread
  const sourceRef = useRef(source)
  sourceRef.current = source

  const list = useInfiniteQuery({
    queryKey: key,
    queryFn: ({ pageParam }) => sourceRef.current.list(pageParam),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => (last.length >= pageSize ? last[last.length - 1]?.id : undefined),
    enabled: signedIn,
  })

  // 未读数：事件流（断开后等一会儿重连），或者定期读取。
  const hasBadge = Boolean(source.badge)
  const hasUnread = Boolean(source.unread)
  const pollInterval = source.pollInterval ?? 60_000
  useEffect(() => {
    if (!signedIn) {
      setUnread(0)
      return
    }
    const ctl = new AbortController()
    const run = async () => {
      let delay = 1000
      let reconnecting = false
      while (!ctl.signal.aborted) {
        try {
          const badge = hasBadge ? sourceRef.current.badge : undefined
          const readUnread = hasUnread ? sourceRef.current.unread : undefined
          if (badge) {
            for await (const e of badge({ signal: ctl.signal })) {
              if (reconnecting) {
                reconnecting = false
                checkNewVersion()
              }
              if (e.event === "badge") {
                setUnread(e.data.unread)
                void queryClient.invalidateQueries({ queryKey: key })
              }
              delay = 1000
            }
            // 服务端零停机重启排空后流会正常结束，下一次重新连通时立刻检查新版本。
            reconnecting = true
          } else if (readUnread) {
            setUnread(await readUnread())
            await sleep(pollInterval, ctl.signal)
            continue
          } else {
            return
          }
        } catch {
          // 断线：稍后重连。
          reconnecting = true
        }
        await sleep(delay, ctl.signal)
        delay = Math.min(delay * 2, 30_000)
      }
    }
    void run()
    return () => ctl.abort()
  }, [signedIn, hasBadge, hasUnread, pollInterval, queryClient, key])

  const items = useMemo(() => list.data?.pages.flat() ?? [], [list.data])
  const setRead = useCallback(
    (match: (n: NotificationItem) => boolean) =>
      queryClient.setQueryData<{ pages: NotificationItem[][]; pageParams: unknown[] }>(key, (data) =>
        data ? { ...data, pages: data.pages.map((p) => p.map((n) => (match(n) ? { ...n, read: true } : n))) } : data,
      ),
    [queryClient, key],
  )
  return {
    unread,
    items,
    loading: list.isPending,
    hasMore: list.hasNextPage,
    loadMore: () => void list.fetchNextPage(),
    async markRead(id) {
      const n = items.find((i) => i.id === id)
      if (!n || n.read) return
      const prevData = queryClient.getQueryData(key)
      const prevUnread = unreadRef.current
      setRead((x) => x.id === id)
      setUnread((u) => Math.max(0, u - 1))
      try {
        await sourceRef.current.markRead([id])
      } catch (err) {
        queryClient.setQueryData(key, prevData)
        setUnread(prevUnread)
        throw err
      }
    },
    async markAllRead() {
      const prevData = queryClient.getQueryData(key)
      const prevUnread = unreadRef.current
      setRead(() => true)
      setUnread(0)
      try {
        await sourceRef.current.markAllRead()
      } catch (err) {
        queryClient.setQueryData(key, prevData)
        setUnread(prevUnread)
        throw err
      }
    },
  }
}
