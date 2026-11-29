// 上下文菜单的数据模型与归一化管线：只描述动作结构，与 DOM、React 和渲染后端解耦。

import type { ReactNode } from "react"

/** 标准段优先级：数字越小越靠前，未指定时默认排在业务主操作区（0）。 */
export const CONTEXT_MENU_PRIORITY = {
  /** 输入框剪切/复制/粘贴/全选等编辑原语。 */
  edit: -30,
  /** 非输入态选中文本的复制及选区扩展动作。 */
  selection: -20,
  /** 链接与图片原语动作。 */
  media: -10,
  /** 业务实体的主操作。 */
  primary: 0,
  /** 次要或辅助业务操作。 */
  secondary: 10,
  /** 视图或工作区级导航与兜底动作。 */
  workspace: 20,
  /** 删除、移除等危险操作，始终沉底并置于分隔线之后。 */
  danger: 100,
} as const

/** 单项普通动作。 */
export interface ContextMenuItemEntry {
  type: "item"
  /** 段内与跨层去重的唯一标识。 */
  id: string
  /** 菜单项文案。 */
  label: string
  /** 左侧图标。 */
  icon?: ReactNode
  /** 快捷键描述，支持 "Mod+C"、"Shift+Delete" 等跨平台写法。 */
  shortcut?: string
  /** 禁用态。 */
  disabled?: boolean
  /** 危险操作：自动归入底部危险段并以红色展示。 */
  danger?: boolean
  /** 点击后是否关闭菜单，默认 true。 */
  closeOnClick?: boolean
  /** 选中后执行的动作。 */
  onSelect: () => void
}

/** 开关勾选菜单项。 */
export interface ContextMenuCheckboxEntry {
  type: "checkbox"
  id: string
  label: string
  icon?: ReactNode
  shortcut?: string
  checked: boolean
  disabled?: boolean
  /** 切换后是否关闭菜单，默认 false，便于连续勾选。 */
  closeOnClick?: boolean
  onChange: (checked: boolean) => void
}

/** 单选分组中的一项。 */
export interface ContextMenuRadioOption {
  value: string
  label: string
  icon?: ReactNode
  shortcut?: string
  disabled?: boolean
}

/** 单选分组菜单项。 */
export interface ContextMenuRadioGroupEntry {
  type: "radio-group"
  id: string
  label?: string
  value: string
  options: readonly ContextMenuRadioOption[]
  /** 切换后是否关闭菜单，默认 true。 */
  closeOnClick?: boolean
  onChange: (value: string) => void
}

/** 级联子菜单项。 */
export interface ContextMenuSubmenuEntry {
  type: "submenu"
  id: string
  label: string
  icon?: ReactNode
  disabled?: boolean
  /** 开启子菜单顶部的实时搜索框，适合成员指派、标签选择等长列表。 */
  searchable?: boolean
  /** 搜索框占位文字，默认读取 tenon.context_menu.search。 */
  searchPlaceholder?: string
  /** 搜索无结果时的提示文字，默认读取 tenon.context_menu.empty。 */
  emptyLabel?: string
  /** 子菜单项列表，可传入函数按需求值。 */
  entries: readonly ContextMenuEntry[] | (() => readonly ContextMenuEntry[])
}

/** 上下文菜单中的一条项。 */
export type ContextMenuEntry =
  | ContextMenuItemEntry
  | ContextMenuCheckboxEntry
  | ContextMenuRadioGroupEntry
  | ContextMenuSubmenuEntry

/** 上下文菜单的一个逻辑分组，非空分组之间自动插入分隔线。 */
export interface ContextMenuSection {
  id: string
  label?: string
  priority?: number
  entries: readonly ContextMenuEntry[]
}

/** 单个 DOM 节点向上下文菜单系统提供的贡献。 */
export interface ContextMenuContribution {
  sections: readonly ContextMenuSection[]
  /** merge 与外层贡献合并（默认）；replace 截断更外层的业务贡献。 */
  mode?: "merge" | "replace"
  /** 菜单打开期间挂上 data-context-menu-open="true" 的语义主体节点；传 null 表示不高亮。 */
  highlightTarget?: HTMLElement | null
  /** 设为 false 时抑制本次菜单的内置编辑/选区/链接/图片原语。 */
  primitives?: boolean
}

/** 节点解析函数允许返回的简写形式。 */
export type ContextMenuResolution =
  | ContextMenuContribution
  | readonly ContextMenuSection[]
  | readonly ContextMenuEntry[]
  | null
  | undefined

/** 右键瞬间可编辑控件的环境快照。 */
export interface ContextMenuEditableSnapshot {
  element: HTMLInputElement | HTMLTextAreaElement | HTMLElement
  isContentEditable: boolean
  readOnly: boolean
  disabled: boolean
  hasSelection: boolean
  selectedText: string
  selectionStart: number | null
  selectionEnd: number | null
  canSelectAll: boolean
}

/** 右键或键盘菜单键触发瞬间采集的环境快照。 */
export interface ContextMenuSnapshot {
  x: number
  y: number
  target: EventTarget | null
  targetElement: HTMLElement | null
  selectionText: string
  selectionRange: Range | null
  linkHref: string | null
  linkElement: HTMLAnchorElement | null
  imageSrc: string | null
  imageAlt: string
  imageElement: HTMLImageElement | null
  editable: ContextMenuEditableSnapshot | null
  source: "pointer" | "keyboard"
}

/** 根据触发快照计算菜单贡献的函数。 */
export type ContextMenuResolver = (snapshot: ContextMenuSnapshot) => ContextMenuResolution

/** 已规范化、可直接渲染的菜单项（子菜单的函数已求值）。 */
export type NormalizedContextMenuEntry =
  | ContextMenuItemEntry
  | ContextMenuCheckboxEntry
  | ContextMenuRadioGroupEntry
  | (Omit<ContextMenuSubmenuEntry, "entries"> & { entries: readonly NormalizedContextMenuEntry[] })

/** 已规范化、可直接渲染的菜单分组。 */
export interface NormalizedContextMenuSection {
  id: string
  label?: string
  priority: number
  entries: readonly NormalizedContextMenuEntry[]
}

/** 判断值是否为 ContextMenuContribution 对象。 */
function isContribution(value: unknown): value is ContextMenuContribution {
  return Boolean(
    value &&
      typeof value === "object" &&
      "sections" in value &&
      Array.isArray((value as ContextMenuContribution).sections),
  )
}

/** 判断数组元素是否为 ContextMenuSection（而不是 ContextMenuEntry）。 */
function isSectionArray(items: readonly unknown[]): items is readonly ContextMenuSection[] {
  return (
    items.length > 0 &&
    typeof items[0] === "object" &&
    items[0] !== null &&
    "entries" in items[0] &&
    !("type" in items[0])
  )
}

/** 将简写返回值统一转换为 ContextMenuContribution。 */
export function resolveContextMenuContribution(
  result: ContextMenuResolution,
  defaultHighlightTarget?: HTMLElement | null,
): ContextMenuContribution | null {
  if (!result) return null
  if (isContribution(result)) {
    return {
      ...result,
      highlightTarget: result.highlightTarget === undefined ? defaultHighlightTarget : result.highlightTarget,
    }
  }
  if (Array.isArray(result)) {
    if (result.length === 0) return null
    if (isSectionArray(result)) {
      return { sections: result, highlightTarget: defaultHighlightTarget }
    }
    return {
      sections: [
        { id: "default", priority: CONTEXT_MENU_PRIORITY.primary, entries: result as readonly ContextMenuEntry[] },
      ],
      highlightTarget: defaultHighlightTarget,
    }
  }
  return null
}

/** 递归规范化子菜单项，去重并移除空子菜单与空单选组。 */
function normalizeEntries(entries: readonly ContextMenuEntry[], seenIds: Set<string>): NormalizedContextMenuEntry[] {
  const out: NormalizedContextMenuEntry[] = []
  for (const entry of entries) {
    if (seenIds.has(entry.id)) continue
    if (entry.type === "radio-group") {
      if (entry.options.length === 0) continue
      seenIds.add(entry.id)
      out.push(entry)
      continue
    }
    if (entry.type === "submenu") {
      const rawChildren = typeof entry.entries === "function" ? entry.entries() : entry.entries
      const childSeen = new Set<string>()
      const children = normalizeEntries(rawChildren, childSeen)
      if (children.length === 0) continue
      seenIds.add(entry.id)
      out.push({ ...entry, entries: children })
      continue
    }
    seenIds.add(entry.id)
    out.push(entry)
  }
  return out
}

/**
 * 将按“最内层到最外层”顺序收集到的多个菜单贡献合并并规范化：
 *   1. 尊重 mode="replace"，截断更外层贡献；
 *   2. 顶层跨段按 id 去重，内层声明优先；
 *   3. 将所有 danger: true 的顶层 item 归并到底部独立危险段；
 *   4. 按 priority 稳定排序并裁剪空分组与空子菜单。
 */
export function normalizeContextMenu(
  contributions: readonly ContextMenuContribution[],
): NormalizedContextMenuSection[] {
  const active: ContextMenuContribution[] = []
  for (const item of contributions) {
    active.push(item)
    if (item.mode === "replace") break
  }

  const seenIds = new Set<string>()
  const sectionMap = new Map<string, { section: NormalizedContextMenuSection; order: number }>()
  const dangerEntries: ContextMenuItemEntry[] = []
  let order = 0

  for (const contribution of active) {
    for (const sec of contribution.sections) {
      const normalRaw: ContextMenuEntry[] = []
      for (const entry of sec.entries) {
        if (entry.type === "item" && entry.danger) {
          if (!seenIds.has(entry.id)) {
            seenIds.add(entry.id)
            dangerEntries.push(entry)
          }
          continue
        }
        normalRaw.push(entry)
      }
      const normalized = normalizeEntries(normalRaw, seenIds)
      if (normalized.length === 0) continue
      const existing = sectionMap.get(sec.id)
      if (existing) {
        existing.section = {
          ...existing.section,
          entries: [...existing.section.entries, ...normalized],
        }
      } else {
        sectionMap.set(sec.id, {
          order: order++,
          section: {
            id: sec.id,
            label: sec.label,
            priority: sec.priority ?? CONTEXT_MENU_PRIORITY.primary,
            entries: normalized,
          },
        })
      }
    }
  }

  if (dangerEntries.length > 0) {
    sectionMap.set("__danger__", {
      order: order++,
      section: {
        id: "__danger__",
        priority: CONTEXT_MENU_PRIORITY.danger,
        entries: dangerEntries,
      },
    })
  }

  return [...sectionMap.values()]
    .sort((a, b) => a.section.priority - b.section.priority || a.order - b.order)
    .map((x) => x.section)
}

/** 将跨平台快捷键描述格式化为当前平台展示文案，例如 Mod+C -> ⌘C 或 Ctrl+C。 */
export function formatShortcut(shortcut: string, isMac: boolean): string {
  const parts = shortcut
    .split("+")
    .map((p) => p.trim())
    .filter(Boolean)
  if (parts.length === 0) return ""
  const mapped = parts.map((part) => {
    switch (part.toLowerCase()) {
      case "mod":
        return isMac ? "⌘" : "Ctrl"
      case "cmd":
      case "meta":
        return isMac ? "⌘" : "Win"
      case "ctrl":
      case "control":
        return isMac ? "⌃" : "Ctrl"
      case "alt":
      case "option":
        return isMac ? "⌥" : "Alt"
      case "shift":
        return isMac ? "⇧" : "Shift"
      case "enter":
      case "return":
        return isMac ? "↩" : "Enter"
      case "backspace":
        return isMac ? "⌫" : "Backspace"
      case "delete":
      case "del":
        return isMac ? "⌦" : "Del"
      case "esc":
      case "escape":
        return "Esc"
      default:
        return part.length === 1 ? part.toUpperCase() : part
    }
  })
  return isMac ? mapped.join("") : mapped.join("+")
}
