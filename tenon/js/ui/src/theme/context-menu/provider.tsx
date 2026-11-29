// 上下文菜单全局单实例宿主与渲染器：
//   - 整个窗口仅挂载一个浮层与事件监听器，通过 DOM 冒泡路径实时采集上下文；
//   - mode="registered"（默认）：仅在命中已注册节点时接管右键；
//   - mode="global"：接管全部右键菜单，叠加内置编辑/选区/链接/图片原语与空白处兜底，按住 Shift+右键或标记 data-native-context-menu 可呼出浏览器原生菜单；
//   - 子树可通过 useContextMenuScope 在当前路由或面板期间叠加 mode、fallback、onInspectImage 等配置。

import { Menu, ScrollArea, Text } from "@mantine/core"
import { useOs } from "@mantine/hooks"
import { IconSearch } from "@tabler/icons-react"
import {
  createContext,
  Fragment,
  type ReactNode,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
} from "react"
import { useText } from "../../i18n/i18n"
import {
  type ContextMenuContribution,
  type ContextMenuResolution,
  type ContextMenuResolver,
  type ContextMenuSnapshot,
  formatShortcut,
  type NormalizedContextMenuEntry,
  type NormalizedContextMenuSection,
  normalizeContextMenu,
  resolveContextMenuContribution,
} from "./model"
import { buildPrimitiveSections, captureContextMenuSnapshot, type PrimitiveSectionOptions } from "./primitives"
import { buildAncestorPath, collectContextMenuFromPath } from "./registry"

/** 上下文菜单接管模式：registered 仅接管已注册元素；global 接管整个文档并关闭浏览器默认右键菜单。 */
export type ContextMenuMode = "registered" | "global"

/** ContextMenuProvider 与局部作用域共享的配置项。 */
export interface ContextMenuOptions extends PrimitiveSectionOptions {
  /** 接管模式：默认 registered。 */
  mode?: ContextMenuMode
  /** 是否在 global 模式下叠加内置语义原语（编辑、文本选区、链接、图片），默认 true。 */
  primitives?: boolean
  /** 未命中任何业务节点与原语时（例如空白背景）的兜底菜单；省略时静默不弹出。 */
  fallback?: ContextMenuResolver
  /** 禁用上下文菜单宿主（全部交还浏览器原生菜单）。 */
  disabled?: boolean
}

/** ContextMenuProvider 的属性。 */
export interface ContextMenuProviderProps extends ContextMenuOptions {
  children: ReactNode
}

/** 供表格行等命令式调用方使用的上下文菜单控制器。 */
export interface ContextMenuController {
  /** 在指针事件位置打开上下文菜单，自动叠加路径上的原语与归一化管线。 */
  openAtEvent: (
    event: MouseEvent | React.MouseEvent,
    resolution: ContextMenuResolution,
    options?: { highlightTarget?: HTMLElement | null; primitives?: boolean },
  ) => void
  /** 关闭当前打开的上下文菜单。 */
  close: () => void
}

interface ScopeEntry {
  id: number
  options: ContextMenuOptions
}

interface InternalContextValue {
  controller: ContextMenuController
  upsertScope: (id: number, options: ContextMenuOptions) => void
  removeScope: (id: number) => void
}

const ContextMenuInternalContext = createContext<InternalContextValue | null>(null)

interface OpenState {
  seq: number
  x: number
  y: number
  sections: NormalizedContextMenuSection[]
  highlightTarget: HTMLElement | null
}

/** 获取当前上下文菜单控制器（供 DataTable 等命令式入口使用）；未处于 Provider 中时返回 null。 */
export function useContextMenuController(): ContextMenuController | null {
  return useContext(ContextMenuInternalContext)?.controller ?? null
}

/** 在当前路由或子树生命周期内动态覆写上下文菜单配置（如工作区级 fallback 或灯箱回调）。 */
export function useContextMenuScope(options: ContextMenuOptions | null | undefined): void {
  const ctx = useContext(ContextMenuInternalContext)
  const idRef = useRef<number | null>(null)
  if (idRef.current === null) {
    idRef.current = nextScopeId++
  }
  const id = idRef.current
  useEffect(() => {
    if (!ctx || !options) return
    ctx.upsertScope(id, options)
    return () => ctx.removeScope(id)
  }, [ctx, id, options])
}

let nextScopeId = 1

/** 判断当前设备是否主要为粗指针触屏，移动端保留系统原生选词与长按体验。 */
function isCoarseTouchPointer(event: MouseEvent): boolean {
  if (typeof window === "undefined" || typeof window.matchMedia !== "function") return false
  const pointerType = (event as PointerEvent).pointerType
  if (pointerType === "touch") return true
  if (pointerType === "mouse" || pointerType === "pen") return false
  return window.matchMedia("(pointer: coarse)").matches && !window.matchMedia("(pointer: fine)").matches
}

/** 判断目标节点或其祖先是否显式放行原生右键菜单。 */
function isNativeEscapeTarget(target: EventTarget | null): boolean {
  if (typeof HTMLElement === "undefined") return false
  const el = target instanceof HTMLElement ? target : target instanceof Node ? target.parentElement : null
  return Boolean(el?.closest("[data-native-context-menu]"))
}

/** 判断目标节点是否位于当前已打开的上下文菜单浮层内部。 */
function isInsideMenuDropdown(target: EventTarget | null): boolean {
  if (typeof HTMLElement === "undefined") return false
  const el = target instanceof HTMLElement ? target : target instanceof Node ? target.parentElement : null
  return Boolean(el?.closest("[data-tn-context-menu-dropdown]"))
}

/** 将根配置与活跃作用域栈按从外到内合并为生效配置。 */
function resolveEffectiveOptions(
  base: ContextMenuOptions,
  scopes: readonly ScopeEntry[],
): Required<Pick<ContextMenuOptions, "mode" | "primitives" | "disabled">> &
  Omit<ContextMenuOptions, "mode" | "primitives" | "disabled"> {
  let merged: ContextMenuOptions = { ...base }
  for (const s of scopes) {
    merged = {
      ...merged,
      ...Object.fromEntries(Object.entries(s.options).filter(([, v]) => v !== undefined)),
    }
  }
  return {
    ...merged,
    mode: merged.mode ?? "registered",
    primitives: merged.primitives ?? true,
    disabled: merged.disabled ?? false,
  }
}

/** 全局单实例上下文菜单宿主；若嵌套在已有 Provider 内部，自动退化为配置覆写作用域。 */
export function ContextMenuProvider({ children, ...baseProps }: ContextMenuProviderProps): ReactNode {
  const parent = useContext(ContextMenuInternalContext)
  if (parent) {
    return <NestedContextMenuScope options={baseProps}>{children}</NestedContextMenuScope>
  }
  return <RootContextMenuProvider {...baseProps}>{children}</RootContextMenuProvider>
}

function NestedContextMenuScope({
  options,
  children,
}: {
  options: ContextMenuOptions
  children: ReactNode
}): ReactNode {
  useContextMenuScope(options)
  return children
}

function RootContextMenuProvider({
  children,
  mode,
  primitives,
  fallback,
  disabled,
  onInspectImage,
  onPasteDenied,
  onCopied,
}: ContextMenuProviderProps): ReactNode {
  const t = useText()
  const os = useOs()
  const isMac = os === "macos" || os === "ios"
  const [openState, setOpenState] = useState<OpenState | null>(null)
  const seqRef = useRef(0)
  const scopesRef = useRef<ScopeEntry[]>([])
  const baseOptionsRef = useRef<ContextMenuOptions>({})
  baseOptionsRef.current = { mode, primitives, fallback, disabled, onInspectImage, onPasteDenied, onCopied }
  const tRef = useRef(t)
  tRef.current = t

  const upsertScope = useCallback((id: number, options: ContextMenuOptions) => {
    const idx = scopesRef.current.findIndex((s) => s.id === id)
    if (idx >= 0) {
      scopesRef.current[idx] = { id, options }
    } else {
      scopesRef.current.push({ id, options })
    }
  }, [])

  const removeScope = useCallback((id: number) => {
    scopesRef.current = scopesRef.current.filter((s) => s.id !== id)
  }, [])

  const close = useCallback(() => {
    setOpenState(null)
  }, [])

  // 维护当前被右键的语义主体高亮属性，菜单关闭或切换目标时立刻清除。
  useEffect(() => {
    const target = openState?.highlightTarget
    if (!target) return
    target.setAttribute("data-context-menu-open", "true")
    return () => {
      target.removeAttribute("data-context-menu-open")
    }
  }, [openState?.highlightTarget])

  // 根据快照与业务贡献列表完成原语叠加、兜底解析和归一化并打开浮层。
  const openResolved = useCallback(
    (
      snapshot: ContextMenuSnapshot,
      businessContributions: readonly ContextMenuContribution[],
      highlightTarget: HTMLElement | null,
      includePrimitives: boolean,
    ): boolean => {
      const opts = resolveEffectiveOptions(baseOptionsRef.current, scopesRef.current)
      // 先按 mode="replace" 截断外层业务贡献，再正交叠加内置原语（由 includePrimitives 独立控制）。
      const activeBusiness: ContextMenuContribution[] = []
      for (const item of businessContributions) {
        activeBusiness.push(item)
        if (item.mode === "replace") break
      }
      const all: ContextMenuContribution[] = activeBusiness.map((item) => ({ ...item, mode: "merge" }))

      const shouldAddPrimitives =
        includePrimitives && opts.primitives && (opts.mode === "global" || activeBusiness.length > 0)
      if (shouldAddPrimitives) {
        const primSections = buildPrimitiveSections(snapshot, tRef.current, {
          onInspectImage: opts.onInspectImage,
          onPasteDenied: opts.onPasteDenied,
          onCopied: opts.onCopied,
        })
        if (primSections.length > 0) {
          all.push({ sections: primSections })
        }
      }

      let sections = normalizeContextMenu(all)
      if (sections.length === 0 && opts.mode === "global" && opts.fallback) {
        const fb = resolveContextMenuContribution(opts.fallback(snapshot), null)
        if (fb) sections = normalizeContextMenu([fb])
      }

      if (sections.length === 0) {
        setOpenState(null)
        return false
      }

      seqRef.current += 1
      setOpenState({
        seq: seqRef.current,
        x: snapshot.x,
        y: snapshot.y,
        sections,
        highlightTarget,
      })
      return true
    },
    [],
  )

  const openAtEvent = useCallback<ContextMenuController["openAtEvent"]>(
    (event, resolution, options) => {
      const nativeEvent = "nativeEvent" in event ? event.nativeEvent : event
      if (nativeEvent.shiftKey || isNativeEscapeTarget(nativeEvent.target)) return
      const snapshot = captureContextMenuSnapshot(
        nativeEvent.target,
        nativeEvent.clientX,
        nativeEvent.clientY,
        "pointer",
      )
      const defaultHighlight =
        options?.highlightTarget !== undefined
          ? options.highlightTarget
          : (snapshot.targetElement?.closest<HTMLElement>("tr") ?? snapshot.targetElement)
      const contribution = resolveContextMenuContribution(resolution, defaultHighlight)
      if (!contribution) return
      nativeEvent.preventDefault()
      nativeEvent.stopPropagation()
      const includePrimitives = options?.primitives ?? contribution.primitives ?? true
      openResolved(snapshot, [contribution], contribution.highlightTarget ?? null, includePrimitives)
    },
    [openResolved],
  )

  // 全局右键捕获与键盘菜单键支持（ContextMenu / Shift+F10）。
  useEffect(() => {
    if (typeof document === "undefined") return

    const onContextMenu = (event: MouseEvent) => {
      const opts = resolveEffectiveOptions(baseOptionsRef.current, scopesRef.current)
      if (opts.disabled) return
      if (event.defaultPrevented) return
      // 在已打开的自定义菜单内部右键直接吞掉，不露出浏览器菜单。
      if (isInsideMenuDropdown(event.target)) {
        event.preventDefault()
        return
      }
      // Shift+右键或显式标记 data-native-context-menu 始终放行浏览器原生菜单。
      if (event.shiftKey || isNativeEscapeTarget(event.target)) return
      if (isCoarseTouchPointer(event)) return

      const snapshot = captureContextMenuSnapshot(event.target, event.clientX, event.clientY, "pointer")
      const path =
        typeof event.composedPath === "function" ? event.composedPath() : buildAncestorPath(snapshot.targetElement)
      const collected = collectContextMenuFromPath(path, snapshot)

      // registered 模式下若路径上没有任何已注册节点，放行浏览器原生菜单。
      if (opts.mode === "registered" && collected.contributions.length === 0) {
        setOpenState(null)
        return
      }

      event.preventDefault()
      openResolved(snapshot, collected.contributions, collected.highlightTarget, collected.includePrimitives)
    }

    const onKeyDown = (event: KeyboardEvent) => {
      const opts = resolveEffectiveOptions(baseOptionsRef.current, scopesRef.current)
      if (opts.disabled) return
      const isMenuKey = event.key === "ContextMenu" || (event.shiftKey && event.key === "F10")
      if (!isMenuKey) return
      const active = document.activeElement instanceof HTMLElement ? document.activeElement : document.body
      if (isNativeEscapeTarget(active)) return
      const rect = active.getBoundingClientRect()
      const x = Math.max(8, Math.min(window.innerWidth - 8, rect.left + Math.min(rect.width / 2, 24)))
      const y = Math.max(8, Math.min(window.innerHeight - 8, rect.bottom))
      const snapshot = captureContextMenuSnapshot(active, x, y, "keyboard")
      const collected = collectContextMenuFromPath(buildAncestorPath(active), snapshot)
      if (opts.mode === "registered" && collected.contributions.length === 0) return
      event.preventDefault()
      openResolved(snapshot, collected.contributions, collected.highlightTarget, collected.includePrimitives)
    }

    document.addEventListener("contextmenu", onContextMenu)
    document.addEventListener("keydown", onKeyDown)
    return () => {
      document.removeEventListener("contextmenu", onContextMenu)
      document.removeEventListener("keydown", onKeyDown)
    }
  }, [openResolved])

  // 打开态下的自动收起：外部滚动、窗口失焦、尺寸变化或历史导航时关闭菜单。
  useEffect(() => {
    if (!openState || typeof window === "undefined") return
    const onScroll = (event: Event) => {
      if (isInsideMenuDropdown(event.target)) return
      setOpenState(null)
    }
    const onDismiss = () => setOpenState(null)
    window.addEventListener("scroll", onScroll, true)
    window.addEventListener("blur", onDismiss)
    window.addEventListener("resize", onDismiss)
    window.addEventListener("popstate", onDismiss)
    return () => {
      window.removeEventListener("scroll", onScroll, true)
      window.removeEventListener("blur", onDismiss)
      window.removeEventListener("resize", onDismiss)
      window.removeEventListener("popstate", onDismiss)
    }
  }, [openState])

  const controller = useMemo<ContextMenuController>(() => ({ openAtEvent, close }), [openAtEvent, close])
  const contextValue = useMemo<InternalContextValue>(
    () => ({ controller, upsertScope, removeScope }),
    [controller, upsertScope, removeScope],
  )

  return (
    <ContextMenuInternalContext.Provider value={contextValue}>
      {children}
      {openState && (
        <Menu
          key={openState.seq}
          opened
          onChange={(opened) => {
            if (!opened) setOpenState(null)
          }}
          withinPortal
          position="bottom-start"
          offset={2}
          shadow="md"
          trapFocus={false}
          returnFocus={false}
          loop
          middlewares={{ flip: true, shift: { padding: 8 } }}
          transitionProps={{ duration: 90 }}
          zIndex={400}
        >
          <Menu.Target>
            <div
              aria-hidden
              style={{
                position: "fixed",
                left: openState.x,
                top: openState.y,
                width: 0,
                height: 0,
                pointerEvents: "none",
              }}
            />
          </Menu.Target>
          <Menu.Dropdown className="tn-context-menu-dropdown" data-tn-context-menu-dropdown="true">
            {openState.sections.map((section, idx) => (
              <Fragment key={section.id}>
                {idx > 0 && <Menu.Divider />}
                {section.label && <Menu.Label>{section.label}</Menu.Label>}
                {renderEntries(section.entries, isMac, close, t)}
              </Fragment>
            ))}
          </Menu.Dropdown>
        </Menu>
      )}
    </ContextMenuInternalContext.Provider>
  )
}

/** 渲染快捷键右侧提示。 */
function renderShortcut(shortcut: string | undefined, isMac: boolean): ReactNode {
  if (!shortcut) return undefined
  const formatted = formatShortcut(shortcut, isMac)
  if (!formatted) return undefined
  return <span className="tn-context-menu-shortcut">{formatted}</span>
}

/** 递归渲染规范化后的上下文菜单项集合。 */
function renderEntries(
  entries: readonly NormalizedContextMenuEntry[],
  isMac: boolean,
  close: () => void,
  t: ReturnType<typeof useText>,
): ReactNode {
  return entries.map((entry) => {
    switch (entry.type) {
      case "item":
        return (
          <Menu.Item
            key={entry.id}
            leftSection={entry.icon}
            rightSection={renderShortcut(entry.shortcut, isMac)}
            color={entry.danger ? "red" : undefined}
            disabled={entry.disabled}
            closeMenuOnClick={entry.closeOnClick ?? true}
            onClick={() => {
              entry.onSelect()
              if (entry.closeOnClick ?? true) close()
            }}
          >
            {entry.label}
          </Menu.Item>
        )

      case "checkbox":
        return <CheckboxItemRenderer key={entry.id} entry={entry} isMac={isMac} close={close} />

      case "radio-group":
        return <RadioGroupRenderer key={entry.id} entry={entry} isMac={isMac} close={close} />

      case "submenu":
        return <SubmenuRenderer key={entry.id} entry={entry} isMac={isMac} close={close} t={t} />
      default:
        return null
    }
  })
}

/** 勾选菜单项渲染器：在连续勾选（closeOnClick=false）期间即时反馈勾选态。 */
function CheckboxItemRenderer({
  entry,
  isMac,
  close,
}: {
  entry: Extract<NormalizedContextMenuEntry, { type: "checkbox" }>
  isMac: boolean
  close: () => void
}): ReactNode {
  const [checked, setChecked] = useState(entry.checked)
  return (
    <Menu.CheckboxItem
      checked={checked}
      disabled={entry.disabled}
      closeMenuOnClick={entry.closeOnClick ?? false}
      rightSection={renderShortcut(entry.shortcut, isMac)}
      onChange={(next) => {
        setChecked(next)
        entry.onChange(next)
        if (entry.closeOnClick) close()
      }}
    >
      {entry.label}
    </Menu.CheckboxItem>
  )
}

/** 单选分组渲染器：支持连续切换而不关闭菜单时的即时选中反馈。 */
function RadioGroupRenderer({
  entry,
  isMac,
  close,
}: {
  entry: Extract<NormalizedContextMenuEntry, { type: "radio-group" }>
  isMac: boolean
  close: () => void
}): ReactNode {
  const [value, setValue] = useState(entry.value)
  return (
    <>
      {entry.label && <Menu.Label>{entry.label}</Menu.Label>}
      <Menu.RadioGroup
        value={value}
        onChange={(next) => {
          setValue(next)
          entry.onChange(next)
          if (entry.closeOnClick ?? true) close()
        }}
      >
        {entry.options.map((opt) => (
          <Menu.RadioItem
            key={opt.value}
            value={opt.value}
            disabled={opt.disabled}
            closeMenuOnClick={entry.closeOnClick ?? true}
            rightSection={renderShortcut(opt.shortcut, isMac)}
          >
            {opt.label}
          </Menu.RadioItem>
        ))}
      </Menu.RadioGroup>
    </>
  )
}

/** 级联子菜单渲染器：支持可选实时搜索过滤与长列表内部滚动。 */
function SubmenuRenderer({
  entry,
  isMac,
  close,
  t,
}: {
  entry: Extract<NormalizedContextMenuEntry, { type: "submenu" }>
  isMac: boolean
  close: () => void
  t: ReturnType<typeof useText>
}): ReactNode {
  const [query, setQuery] = useState("")
  const needle = query.trim().toLowerCase()
  const filtered = useMemo(() => {
    if (!entry.searchable || !needle) return entry.entries
    return entry.entries.filter((child) => {
      if (child.type === "radio-group") {
        return (
          child.label?.toLowerCase().includes(needle) ||
          child.options.some((o) => o.label.toLowerCase().includes(needle))
        )
      }
      return child.label.toLowerCase().includes(needle)
    })
  }, [entry.entries, entry.searchable, needle])

  return (
    <Menu.Sub position="right-start" offset={4} openDelay={80} closeDelay={160} safeAreaPolygon>
      <Menu.Sub.Target>
        <Menu.Sub.Item leftSection={entry.icon} disabled={entry.disabled}>
          {entry.label}
        </Menu.Sub.Item>
      </Menu.Sub.Target>
      <Menu.Sub.Dropdown className="tn-context-menu-dropdown" data-tn-context-menu-dropdown="true">
        {entry.searchable && (
          <Menu.Search
            className="tn-context-menu-search"
            value={query}
            onChange={(e) => setQuery(e.currentTarget.value)}
            placeholder={entry.searchPlaceholder ?? t("tenon.context_menu.search")}
            leftSection={<IconSearch size={13} stroke={1.6} />}
            size="xs"
          />
        )}
        <ScrollArea.Autosize mah={320} type="auto" offsetScrollbars={false}>
          {filtered.length > 0 ? (
            renderEntries(filtered, isMac, close, t)
          ) : (
            <Text size="xs" c="dimmed" px="sm" py="xs">
              {entry.emptyLabel ?? t("tenon.context_menu.empty")}
            </Text>
          )}
        </ScrollArea.Autosize>
      </Menu.Sub.Dropdown>
    </Menu.Sub>
  )
}
