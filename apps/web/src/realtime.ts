import { checkNewVersion } from "@go-tenon/ui"
import { useQueryClient } from "@tanstack/react-query"
import { Centrifuge } from "centrifuge"
import { createContext, useCallback, useContext, useEffect, useRef, useState } from "react"
import { kit } from "./api"
import type { PushAlert } from "./inbox/alerts"

// 实时推送：成员在每个工作区中有一个个人频道，会话有变化（新消息、指派、关闭等）或者自己在别的页面标记了已读时，
// 服务端往里面推送一个事件 { type: "conversation" | "read", id: 会话 ID, seq?: 时间线最新一项的序号 }（服务端的 push.Event）。
// 页面收到后让会话的查询失效，数据仍从接口读取。同一条连接还用来加入打开着的会话的频道（inbox/channel.ts）。

/** channelOf 返回成员 memberId 在工作区 tenantId 中的个人频道，与服务端的 push.Channel 相同。 */
const channelOf = (tenantId: string, memberId: string) => `t:${tenantId}:member:${memberId}`

/** RealtimeContext 是工作区的实时连接，由工作区的布局提供；还没有连上身份时为 null。 */
export const RealtimeContext = createContext<Centrifuge | null>(null)

/** useCentrifuge 返回工作区的实时连接，没有时为 null。 */
export const useCentrifuge = () => useContext(RealtimeContext)

/** PushEvent 是服务端推送到成员个人频道的事件（对应服务端的 push.Event）。 */
interface PushEvent {
  type?: string
  id?: string
  seq?: number
  item_seq?: number
  alert?: PushAlert
}

/** refreshFrom 记录每个会话在推送中发生变化的最早历史消息序号，useTimeline 刷新时据此覆盖历史补译的消息。 */
const refreshFrom = new Map<string, number>()

/** consumeRefreshFrom 取出并清除会话 id 需要回溯刷新的最早消息序号。 */
export function consumeRefreshFrom(id: string): number | undefined {
  const seq = refreshFrom.get(id)
  if (seq !== undefined) refreshFrom.delete(id)
  return seq
}

/**
 * useRealtime 在工作区 slug 中建立实时连接，订阅成员 memberId 的个人频道，返回这条连接交给 RealtimeContext。
 * 收到事件后让会话分组的查询（收件箱的数量、会话列表、会话和时间线）失效，200 毫秒内的多条合并成一次；
 * 若事件带有实时提醒信号（alert），立即回调 onAlert 触发桌面通知或提示音；
 * 断线重连、重新订阅之后也让查询失效，补上断线期间的变化。离开工作区、退出登录时组件卸载，连接随之断开。
 */
export function useRealtime(
  slug: string,
  tenantId: string,
  memberId: string | undefined,
  onAlert?: (ev: { type?: string; id: string; alert: PushAlert }) => void,
): Centrifuge | null {
  const queryClient = useQueryClient()
  const [client, setClient] = useState<Centrifuge | null>(null)
  const alertRef = useRef(onAlert)
  alertRef.current = onAlert
  useEffect(() => {
    if (!memberId) return
    const scheme = location.protocol === "https:" ? "wss" : "ws"
    const centrifuge = new Centrifuge(`${scheme}://${location.host}/t/${slug}/realtime`)
    let timer: ReturnType<typeof setTimeout> | undefined
    const pending = {
      all: false,
      inbox: false,
      tickets: false,
      chats: false,
      views: false,
      contacts: false,
      memberStatus: false,
      conversations: new Set<string>(),
    }
    const flush = () => {
      if (pending.all) {
        pending.all = false
        pending.inbox = false
        pending.tickets = false
        pending.chats = false
        pending.views = false
        pending.contacts = false
        pending.memberStatus = false
        pending.conversations.clear()
        void queryClient.invalidateQueries({ queryKey: kit.queries.conversation.key() })
        void queryClient.invalidateQueries({ queryKey: kit.queries.ticket.key() })
        void queryClient.invalidateQueries({ queryKey: kit.queries.chat.key() })
        void queryClient.invalidateQueries({ queryKey: kit.queries.view.key() })
        void queryClient.invalidateQueries({ queryKey: kit.queries.contact.key() })
        void queryClient.invalidateQueries({ queryKey: ["me", "status"] })
        return
      }
      if (pending.inbox) {
        pending.inbox = false
        void queryClient.invalidateQueries({ queryKey: kit.queries.conversation.inbox().queryKey })
        void queryClient.invalidateQueries({ queryKey: [...kit.queries.conversation.key(), "inbox-list"] })
        void queryClient.invalidateQueries({ queryKey: [...kit.queries.contact.key(), "conversations"] })
      }
      if (pending.tickets) {
        pending.tickets = false
        void queryClient.invalidateQueries({ queryKey: kit.queries.ticket.key() })
      }
      if (pending.chats) {
        pending.chats = false
        void queryClient.invalidateQueries({ queryKey: kit.queries.chat.key() })
        void queryClient.invalidateQueries({ queryKey: [...kit.queries.contact.key(), "conversations"] })
      }
      if (pending.conversations.size > 0) {
        for (const id of pending.conversations) {
          void queryClient.invalidateQueries({ queryKey: kit.queries.conversation.get(id).queryKey })
          void queryClient.invalidateQueries({ queryKey: [...kit.queries.conversation.key(), "timeline", id] })
          void queryClient.invalidateQueries({ queryKey: [...kit.queries.conversation.key(), "items", id] })
          void queryClient.invalidateQueries({ queryKey: [...kit.queries.conversation.key(), "rounds", id] })
        }
        pending.conversations.clear()
      }
      if (pending.views) {
        pending.views = false
        void queryClient.invalidateQueries({ queryKey: kit.queries.view.key() })
        void queryClient.invalidateQueries({ queryKey: [...kit.queries.contact.key(), "views"] })
        void queryClient.invalidateQueries({ queryKey: [...kit.queries.contact.key(), "sidebar"] })
      }
      if (pending.contacts) {
        pending.contacts = false
        void queryClient.invalidateQueries({ queryKey: kit.queries.contact.key() })
      }
      if (pending.memberStatus) {
        pending.memberStatus = false
        void queryClient.invalidateQueries({ queryKey: ["me", "status"] })
      }
    }
    const schedule = () => {
      clearTimeout(timer)
      timer = setTimeout(flush, 200)
    }
    const refreshAll = () => {
      pending.all = true
      schedule()
    }
    // 第一次订阅成功时页面刚刚读过数据，之后每次重新订阅成功都全量补拉断线期间的变化并立即检查前端新版本
    let first = true
    const sub = centrifuge.newSubscription(channelOf(tenantId, memberId))
    sub.on("publication", (ctx) => {
      const ev = ctx.data as PushEvent | undefined
      if (ev?.id && typeof ev.item_seq === "number" && ev.item_seq !== 0) {
        const prev = refreshFrom.get(ev.id)
        refreshFrom.set(ev.id, prev === undefined ? ev.item_seq : Math.min(prev, ev.item_seq))
      }
      if (ev?.id && ev.alert) {
        alertRef.current?.({ type: ev.type, id: ev.id, alert: ev.alert })
      }
      switch (ev?.type) {
        case "conversation":
          pending.inbox = true
          if (ev.id) pending.conversations.add(ev.id)
          break
        case "ticket":
          pending.inbox = true
          pending.tickets = true
          if (ev.id) pending.conversations.add(ev.id)
          break
        case "chat":
          pending.inbox = true
          pending.chats = true
          if (ev.id) pending.conversations.add(ev.id)
          break
        case "read":
          pending.inbox = true
          pending.tickets = true
          pending.chats = true
          if (ev.id) pending.conversations.add(ev.id)
          break
        case "views":
          pending.views = true
          pending.inbox = true
          break
        case "member_status":
          pending.memberStatus = true
          break
        default:
          pending.all = true
      }
      schedule()
    })
    sub.on("subscribed", () => {
      if (!first) {
        refreshAll()
        checkNewVersion()
      }
      first = false
    })
    sub.subscribe()
    centrifuge.connect()
    setClient(centrifuge)
    return () => {
      clearTimeout(timer)
      refreshFrom.clear()
      setClient(null)
      centrifuge.disconnect()
    }
  }, [slug, tenantId, memberId, queryClient])
  return client
}

/** RealtimeStatus 是工作区实时连接的当前状态。 */
export type RealtimeStatus = "connected" | "connecting" | "disconnected"

/** RECONNECT_BANNER_DELAY_MS 是重连横幅的展示延迟：过滤零停机升级导致的毫秒级瞬断。 */
const RECONNECT_BANNER_DELAY_MS = 2_000

/**
 * useRealtimeState 跟踪 Centrifuge 连接状态与浏览器离线状态，
 * 在首次连接成功之后再出现断线/重连时给出状态信号与手动重连方法；
 * connecting 持续超过 RECONNECT_BANNER_DELAY_MS 后才置 reconnectingLong 为 true。
 */
export function useRealtimeState(centrifuge: Centrifuge | null): {
  status: RealtimeStatus
  everConnected: boolean
  reconnectingLong: boolean
  offline: boolean
  reconnect: () => void
} {
  const [status, setStatus] = useState<RealtimeStatus>("connecting")
  const [everConnected, setEverConnected] = useState(false)
  const [reconnectingLong, setReconnectingLong] = useState(false)
  const [offline, setOffline] = useState(() => (typeof navigator !== "undefined" ? !navigator.onLine : false))

  useEffect(() => {
    if (typeof window === "undefined") return
    const onOnline = () => setOffline(false)
    const onOffline = () => setOffline(true)
    window.addEventListener("online", onOnline)
    window.addEventListener("offline", onOffline)
    return () => {
      window.removeEventListener("online", onOnline)
      window.removeEventListener("offline", onOffline)
    }
  }, [])

  useEffect(() => {
    if (!centrifuge) {
      setStatus("disconnected")
      setEverConnected(false)
      return
    }
    setStatus(centrifuge.state as RealtimeStatus)
    if (centrifuge.state === "connected") setEverConnected(true)
    const onConnecting = () => setStatus("connecting")
    const onConnected = () => {
      setStatus("connected")
      setEverConnected(true)
    }
    const onDisconnected = () => setStatus("disconnected")
    centrifuge.on("connecting", onConnecting)
    centrifuge.on("connected", onConnected)
    centrifuge.on("disconnected", onDisconnected)
    return () => {
      centrifuge.off("connecting", onConnecting)
      centrifuge.off("connected", onConnected)
      centrifuge.off("disconnected", onDisconnected)
    }
  }, [centrifuge])

  useEffect(() => {
    if (!everConnected || status !== "connecting") {
      setReconnectingLong(false)
      return
    }
    const timer = setTimeout(() => setReconnectingLong(true), RECONNECT_BANNER_DELAY_MS)
    return () => clearTimeout(timer)
  }, [everConnected, status])

  const reconnect = useCallback(() => {
    if (!centrifuge) return
    centrifuge.disconnect()
    centrifuge.connect()
  }, [centrifuge])

  return { status, everConnected, reconnectingLong, offline, reconnect }
}
