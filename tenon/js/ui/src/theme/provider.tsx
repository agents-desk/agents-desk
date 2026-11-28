// UIProvider：安装 Mantine 的主题、通知、对话框和图标。放在 AppRoot 之外（或 Start 的根文档中）。

import { ModalsProvider } from "@mantine/modals"
import { Notifications } from "@mantine/notifications"
import type { ReactNode } from "react"
import { useText } from "../i18n/i18n"
import { CoreUIProvider, type CoreUIProviderProps } from "./core-provider"

/** UIProvider 的选项。 */
export type UIProviderProps = CoreUIProviderProps

/**
 * 安装主题、通知和图标：
 *
 *   import "@go-tenon/ui/styles.css"
 *   <UIProvider theme={createUiTheme({ preset: "compact" })} colorSchemeKey={app.storage.key("color-scheme")}>
 *     <AppRoot app={app} />
 *   </UIProvider>
 */
export function UIProvider({ children, ...rest }: UIProviderProps): ReactNode {
  const t = useText()
  return (
    <CoreUIProvider {...rest}>
      <Notifications position="top-right" limit={4} />
      <ModalsProvider labels={{ confirm: t("tenon.common.confirm"), cancel: t("tenon.common.cancel") }}>
        {children}
      </ModalsProvider>
    </CoreUIProvider>
  )
}
