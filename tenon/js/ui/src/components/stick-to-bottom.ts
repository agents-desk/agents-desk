// 消息列表/时间线贴底跟随钩子：打开时首次滚动到底部，之后仅当本人发送或停留在底部附近时跟随，
// 用户上翻阅读历史时累计未读条数，并提供“回到底部”按钮所需状态与跳转方法。

import { type RefObject, useCallback, useEffect, useRef, useState } from "react"

/** useStickToBottom 的选项。 */
export interface StickToBottomOptions<T> {
  /** 数据是否已就绪；首次变为 true 时若未 hold 则直接滚动到底部。 */
  ready: boolean
  /** 按时间从旧到新排列的列表。 */
  items: readonly T[]
  /** 提取条目唯一标识，用于在向上翻页插入历史条目或原地更新时准确识别尾部新增条目。 */
  getKey?: (item: T) => string | number
  /** 判断新增条目是否来自当前操作人本人；为 true 时无论当前滚动位置如何均滚到底部。 */
  isOwn?: (item: T) => boolean
  /** 判断新增非本人条目是否计入未读提示（例如排除纯系统事件）；省略时全部计入。 */
  countItem?: (item: T) => boolean
  /** 用于触发平滑贴底跟随的辅助变化值（例如正在输入状态数量）。 */
  followSignal?: number
  /** 为 true 时延后首次滚到底部（例如搜索定位需要先滚到命中条目）。 */
  hold?: boolean
  /** 距离底部的阈值像素，默认 80。 */
  threshold?: number
}

/** 列表上一次的尾部快照，用于区分头部插入历史条目与尾部新增条目。 */
export interface TailSnapshot<T> {
  count: number
  tailItem?: T
  tailKey?: string | number
  seenKeys?: Set<string | number>
}

/** 记录当前列表的长度、尾部条目及已见标识集合。 */
export function captureTailSnapshot<T>(items: readonly T[], getKey?: (item: T) => string | number): TailSnapshot<T> {
  if (items.length === 0) {
    return { count: 0 }
  }
  const tailItem = items[items.length - 1]
  if (!getKey) {
    return { count: items.length, tailItem }
  }
  const seenKeys = new Set<string | number>()
  for (const item of items) {
    seenKeys.add(getKey(item))
  }
  return {
    count: items.length,
    tailItem,
    tailKey: getKey(tailItem),
    seenKeys,
  }
}

/** 计算 items 相对于上一次快照在尾部真正新增的条目，忽略头部插入历史或原地更新。 */
export function findTailAdded<T>(
  items: readonly T[],
  prev: TailSnapshot<T>,
  getKey?: (item: T) => string | number,
): readonly T[] {
  if (items.length === 0) return []
  if (prev.count === 0) return items

  if (getKey) {
    if (prev.tailKey !== undefined) {
      for (let i = items.length - 1; i >= 0; i--) {
        if (getKey(items[i]) === prev.tailKey) {
          return i === items.length - 1 ? [] : items.slice(i + 1)
        }
      }
    }
    // 原尾部条目已移除时，回溯最后一个仍在旧集合中的条目定位尾部增量。
    if (prev.seenKeys) {
      for (let i = items.length - 1; i >= 0; i--) {
        if (prev.seenKeys.has(getKey(items[i]))) {
          return i === items.length - 1 ? [] : items.slice(i + 1)
        }
      }
    }
    return []
  }

  // 未提供 getKey 时，先按尾部条目引用定位，保留旧引用的头部插入直接识别尾部位置。
  if (prev.tailItem !== undefined) {
    for (let i = items.length - 1; i >= 0; i--) {
      if (Object.is(items[i], prev.tailItem)) {
        return i === items.length - 1 ? [] : items.slice(i + 1)
      }
    }
  }

  return items.length > prev.count ? items.slice(prev.count) : []
}

/** useStickToBottom 返回的状态与容器绑定属性。 */
export interface StickToBottom {
  scroller: RefObject<HTMLDivElement | null>
  onScroll: () => void
  showScrollDown: boolean
  unseenCount: number
  scrollToBottom: () => void
  /** 通知钩子首屏定位已完成，后续仅按增量列表执行跟随。 */
  settle: () => void
}

/** 泛型消息列表贴底跟随钩子。 */
export function useStickToBottom<T>({
  ready,
  items,
  getKey,
  isOwn,
  countItem,
  followSignal = 0,
  hold = false,
  threshold = 80,
}: StickToBottomOptions<T>): StickToBottom {
  const scroller = useRef<HTMLDivElement>(null)
  const nearBottom = useRef(true)
  const initialized = useRef(false)
  const prevSnapshot = useRef<TailSnapshot<T>>({ count: 0 })
  const itemsRef = useRef(items)
  itemsRef.current = items
  const getKeyRef = useRef(getKey)
  getKeyRef.current = getKey
  const isOwnRef = useRef(isOwn)
  isOwnRef.current = isOwn
  const countItemRef = useRef(countItem)
  countItemRef.current = countItem
  const [showScrollDown, setShowScrollDown] = useState(false)
  const [unseenCount, setUnseenCount] = useState(0)

  useEffect(() => {
    if (!ready) return
    const el = scroller.current
    if (!el) return
    if (!initialized.current) {
      if (hold) return
      initialized.current = true
      prevSnapshot.current = captureTailSnapshot(items, getKeyRef.current)
      el.scrollTop = el.scrollHeight
      nearBottom.current = true
      return
    }
    const added = findTailAdded(items, prevSnapshot.current, getKeyRef.current)
    prevSnapshot.current = captureTailSnapshot(items, getKeyRef.current)
    if (added.length > 0) {
      const hasOwn = isOwnRef.current ? added.some((it) => isOwnRef.current?.(it)) : false
      if (hasOwn || nearBottom.current) {
        el.scrollTo({ top: el.scrollHeight, behavior: "smooth" })
        nearBottom.current = true
        setShowScrollDown(false)
        setUnseenCount(0)
      } else {
        const incoming = countItemRef.current ? added.filter((it) => countItemRef.current?.(it)).length : added.length
        if (incoming > 0) {
          setUnseenCount((n) => n + incoming)
          setShowScrollDown(true)
        }
      }
    }
  }, [ready, hold, items])

  useEffect(() => {
    if (!initialized.current || followSignal === 0 || !nearBottom.current) return
    const el = scroller.current
    el?.scrollTo({ top: el.scrollHeight, behavior: "smooth" })
  }, [followSignal])

  // 监听列表内部高度变化（如异步图片加载完成），停留在底部时继续贴底。
  useEffect(() => {
    if (!ready || typeof ResizeObserver === "undefined") return
    const el = scroller.current
    const target = el?.firstElementChild
    if (!el || !target) return
    const observer = new ResizeObserver(() => {
      if (!initialized.current || !nearBottom.current) return
      el.scrollTop = el.scrollHeight
    })
    observer.observe(target)
    return () => observer.disconnect()
  }, [ready])

  const onScroll = useCallback(() => {
    const el = scroller.current
    if (!el) return
    const gap = el.scrollHeight - el.scrollTop - el.clientHeight
    nearBottom.current = gap <= threshold
    if (gap <= threshold) {
      setShowScrollDown(false)
      setUnseenCount(0)
    } else if (gap > threshold + 40) {
      setShowScrollDown(true)
    }
  }, [threshold])

  const scrollToBottom = useCallback(() => {
    const el = scroller.current
    if (!el) return
    el.scrollTo({ top: el.scrollHeight, behavior: "smooth" })
    nearBottom.current = true
    setShowScrollDown(false)
    setUnseenCount(0)
  }, [])

  const settle = useCallback(() => {
    if (!initialized.current) {
      initialized.current = true
      prevSnapshot.current = captureTailSnapshot(itemsRef.current, getKeyRef.current)
    }
    const el = scroller.current
    if (!el) return
    const gap = el.scrollHeight - el.scrollTop - el.clientHeight
    nearBottom.current = gap <= threshold
  }, [threshold])

  return { scroller, onScroll, showScrollDown, unseenCount, scrollToBottom, settle }
}
