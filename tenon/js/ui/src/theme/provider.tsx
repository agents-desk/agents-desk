// UIProvider：安装 Mantine 的主题、通知、对话框、上下文菜单和图标。放在 AppRoot 之外（或 Start 的根文档中）。

import { useOs } from "@mantine/hooks"
import { ModalsProvider } from "@mantine/modals"
import { Notifications, notifications } from "@mantine/notifications"
import { type ReactNode, useCallback } from "react"
import { useText } from "../i18n/i18n"
import { type ContextMenuMode, type ContextMenuOptions, ContextMenuProvider, formatShortcut } from "./context-menu"
import { CoreUIProvider, type CoreUIProviderProps } from "./core-provider"

/** UIProvider 的选项。 */
export interface UIProviderProps extends CoreUIProviderProps {
  /**
   * 全局上下文菜单配置：
   *   - 省略或 "registered"：仅接管已通过 useContextMenu / DataTable 注册的元素，其余区域保留浏览器原生菜单；
   *   - "global"：关闭浏览器默认右键菜单，全面接管并叠加内置编辑/选区/链接/图片原语；
   *   - 传入对象时可自定义 mode、primitives、fallback、onInspectImage 等选项。
   */
  contextMenu?: ContextMenuMode | ContextMenuOptions
}

/**
 * 安装主题、通知、对话框、上下文菜单和图标：
 *
 *   import "@go-tenon/ui/styles.css"
 *   <UIProvider theme={createUiTheme({ preset: "compact" })} colorSchemeKey={app.storage.key("color-scheme")}>
 *     <AppRoot app={app} />
 *   </UIProvider>
 */
export function UIProvider({ children, contextMenu, ...rest }: UIProviderProps): ReactNode {
  const t = useText()
  const os = useOs()
  const isMac = os === "macos" || os === "ios"
  const options: ContextMenuOptions = typeof contextMenu === "string" ? { mode: contextMenu } : (contextMenu ?? {})

  const defaultPasteDenied = useCallback(() => {
    notifications.show({
      message: t("tenon.context_menu.paste_hint", { shortcut: formatShortcut("Mod+V", isMac) }),
      autoClose: 3000,
    })
  }, [isMac, t])

  return (
    <CoreUIProvider {...rest}>
      <Notifications position="top-right" limit={4} />
      <ModalsProvider labels={{ confirm: t("tenon.common.confirm"), cancel: t("tenon.common.cancel") }}>
        <ContextMenuProvider onPasteDenied={defaultPasteDenied} {...options}>
          {children}
        </ContextMenuProvider>
      </ModalsProvider>
    </CoreUIProvider>
  )
}
