// 零入侵上下文菜单节点注册表：以 WeakMap 将 DOM 节点映射到上下文解析函数，卸载时自动回收。

import { type RefCallback, useCallback, useRef } from "react"
import {
  type ContextMenuContribution,
  type ContextMenuResolver,
  type ContextMenuSnapshot,
  resolveContextMenuContribution,
} from "./model"

const resolvers = new WeakMap<HTMLElement, ContextMenuResolver>()

/** 为 DOM 节点注册上下文菜单解析器，返回注销函数。 */
export function registerContextMenu(element: HTMLElement, resolver: ContextMenuResolver): () => void {
  resolvers.set(element, resolver)
  return () => {
    if (resolvers.get(element) === resolver) {
      resolvers.delete(element)
    }
  }
}

/**
 * 为任意 DOM 元素绑定上下文菜单解析器，返回稳定的 ref 回调。
 * 不额外包裹 DOM、不修改 user-select，内联 resolver 变化时不会触发重新绑定。
 */
export function useContextMenu<T extends HTMLElement = HTMLElement>(
  resolver: ContextMenuResolver | null | undefined,
  enabled = true,
): RefCallback<T> {
  const resolverRef = useRef<ContextMenuResolver | null | undefined>(resolver)
  const enabledRef = useRef(enabled)
  resolverRef.current = resolver
  enabledRef.current = enabled

  const cleanupRef = useRef<(() => void) | null>(null)
  const stableResolverRef = useRef<ContextMenuResolver>((snapshot) => {
    if (!enabledRef.current || !resolverRef.current) return null
    return resolverRef.current(snapshot)
  })

  return useCallback((node: T | null) => {
    cleanupRef.current?.()
    cleanupRef.current = null
    if (node) {
      cleanupRef.current = registerContextMenu(node, stableResolverRef.current)
    }
  }, [])
}

/** 采集结果：按最内层到最外层排列的业务贡献、应高亮的语义主体及是否保留内置原语。 */
export interface CollectedContextMenu {
  contributions: ContextMenuContribution[]
  highlightTarget: HTMLElement | null
  includePrimitives: boolean
}

/** 沿事件冒泡路径（从最深命中元素向上到根元素）采集全部已注册的上下文菜单贡献。 */
export function collectContextMenuFromPath(
  path: readonly EventTarget[],
  snapshot: ContextMenuSnapshot,
): CollectedContextMenu {
  const contributions: ContextMenuContribution[] = []
  let highlightTarget: HTMLElement | null = null
  let highlightDecided = false
  let includePrimitives = true

  for (const node of path) {
    if (typeof HTMLElement === "undefined" || !(node instanceof HTMLElement)) continue
    const resolver = resolvers.get(node)
    if (!resolver) continue
    const contribution = resolveContextMenuContribution(resolver(snapshot), node)
    if (!contribution) continue
    contributions.push(contribution)
    if (!highlightDecided) {
      highlightTarget = contribution.highlightTarget ?? null
      highlightDecided = true
    }
    if (contribution.primitives === false) {
      includePrimitives = false
    }
    if (contribution.mode === "replace") break
  }

  return { contributions, highlightTarget, includePrimitives }
}

/** 根据目标元素构造从自身到根节点的祖先路径，用于在缺少 composedPath 时回退。 */
export function buildAncestorPath(target: HTMLElement | null): HTMLElement[] {
  const path: HTMLElement[] = []
  let cur = target
  while (cur) {
    path.push(cur)
    cur = cur.parentElement
  }
  return path
}
