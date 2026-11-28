// 多标签的路由代理与快照：依赖 TanStack Router 的 router.stores 结构，由 tabs.test.tsx 校验兼容性。

import type { AnyRouter } from "@tanstack/react-router"
import { tabKey } from "./state"

export type ReadableStore = { get(): unknown; subscribe(listener: () => void): { unsubscribe(): void } }

export const storeNames = ["status", "location", "resolvedLocation", "ids", "matches", "__store"] as const

export type RouteSnapshot = { values: Map<string, unknown>; matches: Map<string, unknown> }

export const leafKeyOf = (matches: readonly { routeId: string; params: Record<string, unknown> }[]): string => {
  const leaf = matches[matches.length - 1]
  return leaf ? tabKey(leaf.routeId, leaf.params) : ""
}

/** 路由空闲、地址已经解析时，记下这一刻的状态。 */
export function takeSnapshot(router: AnyRouter): RouteSnapshot | undefined {
  const s = router.stores
  if (s.status.get() !== "idle" || s.location.get().href !== s.resolvedLocation.get()?.href) return undefined
  const values = new Map<string, unknown>(storeNames.map((name) => [name, s[name].get()]))
  return { values, matches: new Map(s.matches.get().map((m) => [m.routeId as string, m as unknown])) }
}

/** 标签自己的路由：标签是当前显示的页面时读取真实的状态，否则读取快照；其他方法交给真实的路由。 */
export function paneRouter(router: AnyRouter, key: string, snapshot: () => RouteSnapshot | undefined): AnyRouter {
  const s = router.stores
  const live = () => leafKeyOf(s.matches.get() as never) === key
  const gate = (real: ReadableStore, frozen: () => unknown): ReadableStore => ({
    get: () => (live() ? real.get() : frozen()),
    subscribe: (listener) => real.subscribe(listener),
  })
  const stores: Record<string, unknown> = { ...s }
  for (const name of storeNames) stores[name] = gate(s[name] as ReadableStore, () => snapshot()?.values.get(name))
  const byId = new Map<string, ReadableStore>()
  stores.getMatchStore = (id: string) => {
    let store = byId.get(id)
    if (!store) {
      store = gate(s.getMatchStore(id) as ReadableStore, () => snapshot()?.matches.get(id))
      byId.set(id, store)
    }
    return store
  }
  return Object.assign(Object.create(router), { stores }) as AnyRouter
}
