// 标签桥接：让 Core 入口的文档标题、租户切换和用户菜单在不静态引入多标签引擎的前提下对接当前标签状态。

import { useSyncExternalStore } from "react"
import { useI18n, useLanguage } from "../i18n/i18n"
import { type App, useApp } from "./app"
import { createStore, perOwner } from "./store"

/** 当前激活标签的最小展示快照。 */
export interface ActiveTabSnapshot {
  key: string
  title?: string
  customTitle?: string
  href: string
}

/** 解析后的当前激活标签摘要。 */
export interface ActiveTabSummary {
  title: string
  href: string
}

const activeTabOf = perOwner(() => createStore<ActiveTabSnapshot | undefined>(undefined))

let discardHandler: ((app: App, message?: string) => Promise<boolean>) | undefined

/** 注册多标签未保存确认实现，由多标签模块在加载时调用。 */
export function registerDiscardConfirm(fn: (app: App, message?: string) => Promise<boolean>): void {
  discardHandler = fn
}

/** 同步更新当前激活标签的展示快照，由多标签模块在状态变更时写入。 */
export function setActiveTabSnapshot(app: App, snapshot: ActiveTabSnapshot | undefined): void {
  const store = activeTabOf(app)
  const prev = store.get()
  if (
    prev?.key === snapshot?.key &&
    prev?.title === snapshot?.title &&
    prev?.customTitle === snapshot?.customTitle &&
    prev?.href === snapshot?.href
  ) {
    return
  }
  store.set(snapshot)
}

/**
 * 有标签存在未保存的修改时询问是否放弃，返回 true 时继续。
 * 退出登录、切换租户之前调用；未加载多标签模块时直接返回 true。
 */
export async function confirmDiscard(app: App, message?: string): Promise<boolean> {
  return discardHandler ? discardHandler(app, message) : true
}

/** 读取当前激活标签的翻译后标题与地址；未启用多标签或没有激活标签时返回 undefined。 */
export function useActiveTab(): ActiveTabSummary | undefined {
  const app = useApp()
  const store = activeTabOf(app)
  const snapshot = useSyncExternalStore(store.subscribe, store.get, store.get)
  const i18n = useI18n()
  useLanguage()
  if (!snapshot) return undefined
  return {
    title: snapshot.customTitle ?? (snapshot.title ? i18n.t(snapshot.title) : snapshot.href),
    href: snapshot.href,
  }
}
