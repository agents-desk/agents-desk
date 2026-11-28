// 技术标识显示：优先展示友好名称并用 Tooltip 悬停提示内部技术名；无别名时用等宽字体直接展示技术名。

import { Text, Tooltip } from "@mantine/core"
import type { ReactNode } from "react"

/** TechLabel 的选项。 */
export interface TechLabelProps {
  name: string
  label?: string
  fw?: number
  inherit?: boolean
}

/** 展示业务名称与对应技术标识符。 */
export function TechLabel({ name, label, fw, inherit }: TechLabelProps): ReactNode {
  if (!label || label === name) {
    return (
      <Text span size={inherit ? undefined : "sm"} ff="monospace" fw={fw} inherit={inherit}>
        {name}
      </Text>
    )
  }
  return (
    <Tooltip label={name} openDelay={200} withArrow>
      <Text span size={inherit ? undefined : "sm"} fw={fw} inherit={inherit}>
        {label}
      </Text>
    </Tooltip>
  )
}
