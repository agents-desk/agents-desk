// 登录页的布局：登录、注册、找回密码等页面的外框，表单放在其中。居中的卡片（CenteredAuthLayout）和左右分栏（SplitAuthLayout）
// 两种样式，与应用的布局、样式预设任意组合。

import { Alert, Anchor, Group, Stack, Text, Title } from "@mantine/core"
import { useRouter } from "@tanstack/react-router"
import type { ReactNode } from "react"
import { useApp, useSignedIn } from "../app/app"
import { formatDocumentTitle, useDocumentTitle } from "../app/document-title"
import { useText } from "../i18n/i18n"

/**
 * 登录页的浏览器标题：title 和 brand 都是文字时是“标题 - 名称”，例如“登录 - 博客后台”；
 * 只有 title 是文字时只有标题；title 不是文字或 enabled 为 false 时不设置。
 */
function useAuthTitle(title: ReactNode, brand: ReactNode, enabled: boolean): void {
  const page = typeof title === "string" ? title : undefined
  const app = typeof brand === "string" ? brand : undefined
  useDocumentTitle(enabled && page ? formatDocumentTitle(page, app) : undefined)
}

/** CenteredAuthLayout 的选项。 */
export interface CenteredAuthLayoutProps {
  /** 卡片上方的标志图标，显示在 brand 左侧；传入独立 logo 时 brand 保持纯文字即可自动拼入浏览器标签标题。 */
  logo?: ReactNode
  /** 卡片上方的名称或标志。 */
  brand?: ReactNode
  title: ReactNode
  /** 标题下面的一句说明。 */
  description?: ReactNode
  /** 卡片下方，例如“还没有账号？注册”。 */
  footer?: ReactNode
  /** 浏览器标签的标题是“标题 - 名称”（title、brand 是文字时），默认开启；false 时不设置。 */
  documentTitle?: boolean
  children: ReactNode
}

/** 登录、注册、找回密码等页面的样式之一：页面中央一张卡片。 */
export function CenteredAuthLayout({
  logo,
  brand,
  title,
  description,
  footer,
  documentTitle = true,
  children,
}: CenteredAuthLayoutProps): ReactNode {
  useAuthTitle(title, brand, documentTitle)
  return (
    <div className="tn-auth">
      <Stack gap="lg" w="100%" maw={400} align="stretch">
        {(logo || brand) && (
          <Group justify="center" gap="xs">
            {logo}
            {brand}
          </Group>
        )}
        <div className="tn-auth-card">
          <Stack gap={4} mb="xl">
            <Title order={3}>{title}</Title>
            {description && (
              <Text c="dimmed" size="sm">
                {description}
              </Text>
            )}
          </Stack>
          {children}
        </div>
        {footer && (
          <Text ta="center" size="sm" c="dimmed">
            {footer}
          </Text>
        )}
      </Stack>
    </div>
  )
}

/** SplitAuthLayout 的选项。 */
export interface SplitAuthLayoutProps {
  /** 标志图标，显示在 brand 左侧；传入独立 logo 时 brand 保持纯文字即可自动拼入浏览器标签标题。 */
  logo?: ReactNode
  /** 名称或标志：宽屏时在左栏顶部，窄屏时在表单上方。 */
  brand?: ReactNode
  /** 左栏中间的内容，例如一句口号和几条产品介绍。 */
  aside?: ReactNode
  /** 左栏底部的一行小字，例如版权信息。 */
  asideFooter?: ReactNode
  title: ReactNode
  /** 标题下面的一句说明。 */
  description?: ReactNode
  /** 表单下方，例如“还没有账号？注册”。 */
  footer?: ReactNode
  /** 浏览器标签的标题是“标题 - 名称”（title、brand 是文字时），默认开启；false 时不设置。 */
  documentTitle?: boolean
  children: ReactNode
}

/**
 * 登录、注册、找回密码等页面的样式之一：左右分栏，左栏是品牌色的展示区，右栏是表单。
 * 窄屏时只显示表单，标志移到表单上方。
 */
export function SplitAuthLayout({
  logo,
  brand,
  aside,
  asideFooter,
  title,
  description,
  footer,
  documentTitle = true,
  children,
}: SplitAuthLayoutProps): ReactNode {
  useAuthTitle(title, brand, documentTitle)
  return (
    <div className="tn-auth-split">
      <aside className="tn-auth-split-aside">
        {(logo || brand) && (
          <Group gap="xs" className="tn-auth-split-brand">
            {logo}
            {brand}
          </Group>
        )}
        <div className="tn-auth-split-aside-body">{aside}</div>
        {asideFooter && (
          <Text size="xs" className="tn-auth-split-aside-footer">
            {asideFooter}
          </Text>
        )}
      </aside>
      <main className="tn-auth-split-main">
        <Stack gap="xl" w="100%" maw={380}>
          {(logo || brand) && (
            <Group hiddenFrom="md" gap="xs">
              {logo}
              {brand}
            </Group>
          )}
          <Stack gap={4}>
            <Title order={2}>{title}</Title>
            {description && (
              <Text c="dimmed" size="sm">
                {description}
              </Text>
            )}
          </Stack>
          {children}
          {footer && (
            <Text size="sm" c="dimmed">
              {footer}
            </Text>
          )}
        </Stack>
      </main>
    </div>
  )
}

/** SwitchAccountNotice 的选项。 */
export interface SwitchAccountNoticeProps {
  /** 当前已登录账号的姓名或显示名称。 */
  name?: string
  /** 当前已登录账号的邮箱。 */
  email?: string
  /** 放弃切换账号时返回的地址（不含 basepath）；默认使用 app.homePath 或 "/"。 */
  continueTo?: string
  /** 返回按钮文字；默认使用 tenon.switch_account.continue。 */
  continueLabel?: string
}

/**
 * 登录页切换账号提示条：在已登录状态打开登录页（例如 ?switch=1）时提示当前登录身份，
 * 允许用户直接输入新账号切换会话，或放弃切换返回原账号入口。未登录时不渲染。
 */
export function SwitchAccountNotice({ name, email, continueTo, continueLabel }: SwitchAccountNoticeProps): ReactNode {
  const signedIn = useSignedIn()
  const app = useApp()
  const router = useRouter()
  const t = useText()
  const label = name && email && name !== email ? `${name} (${email})` : name || email
  if (!signedIn && !label) return null
  const target = continueTo ?? app.homePath ?? "/"
  return (
    <Alert variant="light" color="bright-blue">
      <Stack gap={4}>
        {label && (
          <Text size="sm" fw={500}>
            {t("tenon.switch_account.signed_in_as", { account: label })}
          </Text>
        )}
        <Text size="xs" c="dimmed">
          {t("tenon.switch_account.description")}
        </Text>
        <div>
          <Anchor
            component="button"
            type="button"
            size="xs"
            onClick={() => {
              void router.navigate({ href: target })
            }}
          >
            {continueLabel ?? t("tenon.switch_account.continue")}
          </Anchor>
        </div>
      </Stack>
    </Alert>
  )
}
