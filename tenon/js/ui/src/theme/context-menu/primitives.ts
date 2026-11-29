// 上下文菜单环境快照与内置语义原语（编辑、文本选区、链接、图片）。

import {
  IconClipboard,
  IconCopy,
  IconDownload,
  IconExternalLink,
  IconLink,
  IconPhoto,
  IconScissors,
  IconSelectAll,
} from "@tabler/icons-react"
import { createElement } from "react"
import type { zhCN } from "../../i18n/zh-CN"
import {
  CONTEXT_MENU_PRIORITY,
  type ContextMenuEditableSnapshot,
  type ContextMenuEntry,
  type ContextMenuSection,
  type ContextMenuSnapshot,
} from "./model"

/** 不可编辑文本输入类型集合：在这些 input 上右键不弹出文字编辑菜单。 */
const NON_TEXT_INPUT_TYPES = new Set([
  "button",
  "checkbox",
  "color",
  "file",
  "hidden",
  "image",
  "radio",
  "range",
  "reset",
  "submit",
])

/** 内置原语构建选项。 */
export interface PrimitiveSectionOptions {
  /** 自定义图片查看器（例如联动 ImageLightbox）；省略时提供新标签打开。 */
  onInspectImage?: (src: string, alt: string) => void
  /** 剪贴板读取被浏览器拒绝时的提示回调。 */
  onPasteDenied?: () => void
  /** 复制链接/图片地址完成后的可选回调。 */
  onCopied?: (text: string) => void
}

/** 构造统一尺寸的菜单图标。 */
function menuIcon(IconComponent: typeof IconCopy) {
  return createElement(IconComponent, { size: 15, stroke: 1.6 })
}

/** 将 EventTarget 解析为最接近的 HTMLElement（处理 TextNode 等非元素节点）。 */
function toElement(target: EventTarget | null): HTMLElement | null {
  if (!target || typeof Node === "undefined") return null
  if (target instanceof HTMLElement) return target
  if (target instanceof Node) return target.parentElement
  return null
}

/** 判断元素是否为可编辑文本框（input/textarea 或 contenteditable）。 */
function resolveEditable(element: HTMLElement | null): ContextMenuEditableSnapshot | null {
  if (!element) return null
  const input = element.closest("input, textarea")
  if (input instanceof HTMLInputElement || input instanceof HTMLTextAreaElement) {
    if (input instanceof HTMLInputElement && NON_TEXT_INPUT_TYPES.has((input.type || "text").toLowerCase())) {
      return null
    }
    const start = input.selectionStart
    const end = input.selectionEnd
    const hasSelection = start !== null && end !== null && end > start
    const selectedText = hasSelection ? input.value.slice(start, end) : ""
    return {
      element: input,
      isContentEditable: false,
      readOnly: input.readOnly,
      disabled: input.disabled,
      hasSelection,
      selectedText,
      selectionStart: start,
      selectionEnd: end,
      canSelectAll: input.value.length > 0,
    }
  }
  const editableRoot = element.closest<HTMLElement>(
    "[contenteditable=''], [contenteditable='true'], [contenteditable='plaintext-only']",
  )
  if (editableRoot?.isContentEditable) {
    const sel = typeof window !== "undefined" ? window.getSelection() : null
    const selectedText = sel && sel.rangeCount > 0 && editableRoot.contains(sel.anchorNode) ? sel.toString() : ""
    return {
      element: editableRoot,
      isContentEditable: true,
      readOnly: false,
      disabled: editableRoot.getAttribute("aria-disabled") === "true",
      hasSelection: selectedText.length > 0,
      selectedText,
      selectionStart: null,
      selectionEnd: null,
      canSelectAll: (editableRoot.textContent ?? "").length > 0,
    }
  }
  return null
}

/** 在右键或键盘菜单键触发瞬间采集完整 DOM 环境快照。 */
export function captureContextMenuSnapshot(
  target: EventTarget | null,
  x: number,
  y: number,
  source: "pointer" | "keyboard",
): ContextMenuSnapshot {
  const targetElement = toElement(target)
  const editable = resolveEditable(targetElement)
  const selection = typeof window !== "undefined" ? window.getSelection() : null
  const selectionText = editable ? editable.selectedText : (selection?.toString() ?? "")
  const selectionRange =
    !editable && selection && selection.rangeCount > 0 ? selection.getRangeAt(0).cloneRange() : null
  const linkElement = targetElement?.closest<HTMLAnchorElement>("a[href]") ?? null
  const linkHref = linkElement?.href || null
  const imageElement =
    targetElement instanceof HTMLImageElement
      ? targetElement
      : (targetElement?.closest<HTMLImageElement>("img[src]") ?? null)
  const imageSrc = imageElement?.currentSrc || imageElement?.src || null
  const imageAlt = imageElement?.alt ?? ""

  return {
    x,
    y,
    target,
    targetElement,
    selectionText,
    selectionRange,
    linkHref,
    linkElement,
    imageSrc,
    imageAlt,
    imageElement,
    editable,
    source,
  }
}

/** 将文本写入系统剪贴板，返回是否成功。 */
export async function copyToClipboard(text: string): Promise<boolean> {
  if (!text) return false
  if (typeof navigator !== "undefined" && navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(text)
      return true
    } catch {
      // 权限受限或非安全上下文时走隐藏文本域复制
    }
  }
  if (typeof document === "undefined") return false
  const textarea = document.createElement("textarea")
  textarea.value = text
  textarea.setAttribute("readonly", "")
  textarea.style.position = "fixed"
  textarea.style.opacity = "0"
  textarea.style.pointerEvents = "none"
  document.body.appendChild(textarea)
  textarea.select()
  let ok = false
  try {
    ok = document.execCommand("copy")
  } finally {
    textarea.remove()
  }
  return ok
}

/** 向受控或原生 input/textarea 写入文本，优先使用 execCommand 保留浏览器撤销栈。 */
function replaceEditableRange(editable: ContextMenuEditableSnapshot, text: string): void {
  const el = editable.element
  el.focus()
  if (!editable.isContentEditable && (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement)) {
    const start = editable.selectionStart ?? el.selectionStart ?? el.value.length
    const end = editable.selectionEnd ?? el.selectionEnd ?? el.value.length
    try {
      el.setSelectionRange(start, end)
    } catch {
      // 部分类型如 email/number 不支持 setSelectionRange
    }
    if (typeof document !== "undefined" && typeof document.execCommand === "function") {
      const inserted = document.execCommand("insertText", false, text)
      if (inserted) return
    }
    const next = el.value.slice(0, start) + text + el.value.slice(end)
    const proto = el instanceof HTMLTextAreaElement ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype
    const setter = Object.getOwnPropertyDescriptor(proto, "value")?.set
    if (setter) {
      setter.call(el, next)
    } else {
      el.value = next
    }
    const caret = start + text.length
    try {
      el.setSelectionRange(caret, caret)
    } catch {
      // 忽略不支持选区的输入类型
    }
    el.dispatchEvent(new Event("input", { bubbles: true }))
    return
  }
  if (editable.isContentEditable && typeof document !== "undefined" && typeof document.execCommand === "function") {
    document.execCommand("insertText", false, text)
  }
}

/** 选中可编辑控件的全部内容。 */
function selectAllInEditable(editable: ContextMenuEditableSnapshot): void {
  const el = editable.element
  el.focus()
  if (!editable.isContentEditable && (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement)) {
    el.select()
    return
  }
  if (typeof window !== "undefined" && typeof document !== "undefined") {
    const range = document.createRange()
    range.selectNodeContents(el)
    const sel = window.getSelection()
    sel?.removeAllRanges()
    sel?.addRange(range)
  }
}

/** 触发图片下载。 */
function downloadUrl(url: string, filename?: string): void {
  if (typeof document === "undefined") return
  const link = document.createElement("a")
  link.href = url
  link.download = filename || ""
  link.target = "_blank"
  link.rel = "noopener noreferrer"
  document.body.appendChild(link)
  link.click()
  link.remove()
}

/** 判断图片地址是否应抑制图片原语（例如极小装饰图标或显式标记 data-no-image-menu）。 */
function shouldShowImagePrimitives(snapshot: ContextMenuSnapshot): boolean {
  if (!snapshot.imageSrc || !snapshot.imageElement) return false
  if (snapshot.imageElement.closest("[data-no-image-menu]")) return false
  return true
}

/** 根据触发快照生成内置语义原语分段（编辑、文本选区、链接、图片）。 */
export function buildPrimitiveSections(
  snapshot: ContextMenuSnapshot,
  t: (id: keyof typeof zhCN, params?: Record<string, string | number>) => string,
  options: PrimitiveSectionOptions = {},
): ContextMenuSection[] {
  const sections: ContextMenuSection[] = []

  // 1. 输入框与富文本编辑原语
  if (snapshot.editable && !snapshot.editable.disabled) {
    const ed = snapshot.editable
    const entries: ContextMenuEntry[] = [
      {
        type: "item",
        id: "tenon.primitive.cut",
        label: t("tenon.context_menu.cut"),
        icon: menuIcon(IconScissors),
        shortcut: "Mod+X",
        disabled: ed.readOnly || !ed.hasSelection,
        onSelect: () => {
          void copyToClipboard(ed.selectedText).then((ok) => {
            if (ok) {
              replaceEditableRange(ed, "")
              options.onCopied?.(ed.selectedText)
            }
          })
        },
      },
      {
        type: "item",
        id: "tenon.primitive.copy",
        label: t("tenon.context_menu.copy"),
        icon: menuIcon(IconCopy),
        shortcut: "Mod+C",
        disabled: !ed.hasSelection,
        onSelect: () => {
          void copyToClipboard(ed.selectedText).then((ok) => {
            if (ok) options.onCopied?.(ed.selectedText)
          })
        },
      },
      {
        type: "item",
        id: "tenon.primitive.paste",
        label: t("tenon.context_menu.paste"),
        icon: menuIcon(IconClipboard),
        shortcut: "Mod+V",
        disabled: ed.readOnly,
        onSelect: () => {
          if (typeof navigator === "undefined" || !navigator.clipboard?.readText) {
            options.onPasteDenied?.()
            return
          }
          void navigator.clipboard
            .readText()
            .then((text) => {
              if (text !== "") replaceEditableRange(ed, text)
            })
            .catch(() => {
              options.onPasteDenied?.()
            })
        },
      },
      {
        type: "item",
        id: "tenon.primitive.select_all",
        label: t("tenon.context_menu.select_all"),
        icon: menuIcon(IconSelectAll),
        shortcut: "Mod+A",
        disabled: !ed.canSelectAll,
        onSelect: () => selectAllInEditable(ed),
      },
    ]
    sections.push({ id: "tenon.edit", priority: CONTEXT_MENU_PRIORITY.edit, entries })
  } else if (snapshot.selectionText.trim() !== "") {
    // 2. 非输入态文本选区复制原语
    const selected = snapshot.selectionText
    sections.push({
      id: "tenon.selection",
      priority: CONTEXT_MENU_PRIORITY.selection,
      entries: [
        {
          type: "item",
          id: "tenon.primitive.copy",
          label: t("tenon.context_menu.copy"),
          icon: menuIcon(IconCopy),
          shortcut: "Mod+C",
          onSelect: () => {
            void copyToClipboard(selected).then((ok) => {
              if (ok) options.onCopied?.(selected)
            })
          },
        },
      ],
    })
  }

  // 3. 链接原语
  if (snapshot.linkHref) {
    const href = snapshot.linkHref
    sections.push({
      id: "tenon.link",
      priority: CONTEXT_MENU_PRIORITY.media,
      entries: [
        {
          type: "item",
          id: "tenon.primitive.open_link",
          label: t("tenon.context_menu.open_link"),
          icon: menuIcon(IconExternalLink),
          onSelect: () => {
            if (typeof window !== "undefined") window.open(href, "_blank", "noopener,noreferrer")
          },
        },
        {
          type: "item",
          id: "tenon.primitive.copy_link",
          label: t("tenon.context_menu.copy_link"),
          icon: menuIcon(IconLink),
          onSelect: () => {
            void copyToClipboard(href).then((ok) => {
              if (ok) options.onCopied?.(href)
            })
          },
        },
      ],
    })
  }

  // 4. 图片原语
  if (shouldShowImagePrimitives(snapshot) && snapshot.imageSrc) {
    const src = snapshot.imageSrc
    const alt = snapshot.imageAlt
    sections.push({
      id: "tenon.image",
      priority: CONTEXT_MENU_PRIORITY.media + 1,
      entries: [
        options.onInspectImage
          ? {
              type: "item",
              id: "tenon.primitive.inspect_image",
              label: t("tenon.context_menu.inspect_image"),
              icon: menuIcon(IconPhoto),
              onSelect: () => options.onInspectImage?.(src, alt),
            }
          : {
              type: "item",
              id: "tenon.primitive.open_image",
              label: t("tenon.context_menu.open_image"),
              icon: menuIcon(IconExternalLink),
              onSelect: () => {
                if (typeof window !== "undefined") window.open(src, "_blank", "noopener,noreferrer")
              },
            },
        {
          type: "item",
          id: "tenon.primitive.copy_image_url",
          label: t("tenon.context_menu.copy_image_url"),
          icon: menuIcon(IconLink),
          onSelect: () => {
            void copyToClipboard(src).then((ok) => {
              if (ok) options.onCopied?.(src)
            })
          },
        },
        {
          type: "item",
          id: "tenon.primitive.download_image",
          label: t("tenon.context_menu.download_image"),
          icon: menuIcon(IconDownload),
          onSelect: () => downloadUrl(src, alt || undefined),
        },
      ],
    })
  }

  return sections
}
