// 错误页：403、404、500、网络错误与多租户入口错误。RouteError 是路由的 defaultErrorComponent，按错误的种类选择页面；
// TenantRouteError 用作租户布局路由的 errorComponent，在 404/403 时提供当前身份提示、切换账号与退出代为登录入口。

import { describeError } from "@go-tenon/client"
import { Alert, Button, Group, Stack, Text, Title } from "@mantine/core"
import { type ErrorComponentProps, Link, useRouter, useRouterState } from "@tanstack/react-router"
import { type ReactNode, useEffect, useState } from "react"
import { isForbidden, useApp, useReportError, useSignedIn } from "../app/app"
import { loginUrl } from "../app/redirect"
import { checkNewVersion } from "../app/version"
import { type UiMessageId, useText } from "../i18n/i18n"

/** 动态代码块或样式表在发版替换后加载失败时的常见浏览器报错模式。 */
const chunkLoadErrorPattern =
  /Failed to fetch dynamically imported module|Importing a module script failed|error loading dynamically imported module|Unable to preload CSS/i

/** 报告 err 是否是发布新版本后旧代码块或样式表失效导致的加载失败。 */
export function isChunkLoadError(err: unknown): boolean {
  const message = err instanceof Error ? err.message : typeof err === "string" ? err : ""
  return chunkLoadErrorPattern.test(message)
}

/** 错误页的种类。 */
export type ErrorPageKind = "forbidden" | "not_found" | "server" | "network"

// 每种错误页的状态码、标题和说明的消息 ID。
const copy: Record<ErrorPageKind, { code: string; title: UiMessageId; description: UiMessageId }> = {
  forbidden: {
    code: "403",
    title: "tenon.error_page.forbidden_title",
    description: "tenon.error_page.forbidden_description",
  },
  not_found: {
    code: "404",
    title: "tenon.error_page.not_found_title",
    description: "tenon.error_page.not_found_description",
  },
  server: { code: "500", title: "tenon.error_page.server_title", description: "tenon.error_page.server_description" },
  network: { code: "", title: "tenon.error_page.network_title", description: "tenon.error_page.network_description" },
}

/** ErrorPage 的选项。 */
export interface ErrorPageProps {
  kind: ErrorPageKind
  /** 替换默认的标题。 */
  title?: ReactNode
  /** 替换默认的说明。 */
  description?: ReactNode
  /** 操作按钮；默认是“回到首页”。 */
  actions?: ReactNode
  /** 请求 ID，便于反馈问题时定位。 */
  requestId?: string
}

/** 错误页。 */
export function ErrorPage({ kind, title, description, actions, requestId }: ErrorPageProps): ReactNode {
  const t = useText()
  const c = copy[kind]
  return (
    <div className="tn-error" role={kind === "server" || kind === "network" ? "alert" : undefined}>
      <Stack align="center" gap="sm" maw={420}>
        {c.code && <div className="tn-error-code">{c.code}</div>}
        <Title order={3}>{title ?? t(c.title)}</Title>
        <Text component="div" c="dimmed" size="sm">
          {description ?? t(c.description)}
        </Text>
        <Group mt="md" gap="sm">
          {actions ?? (
            <Button component={Link} to="/" variant="default">
              {t("tenon.error_page.home")}
            </Button>
          )}
        </Group>
        {requestId && (
          <Text size="xs" c="dimmed" mt="md" ff="monospace">
            {t("tenon.error_page.request_id", { id: requestId })}
          </Text>
        )}
      </Stack>
    </div>
  )
}

/** 404 页面，用作路由的 defaultNotFoundComponent。 */
export function NotFoundPage(): ReactNode {
  return <ErrorPage kind="not_found" />
}

/** 路由的错误组件，用作 defaultErrorComponent：没有权限显示 403，不存在显示 404，旧代码块失效提示刷新，其他显示可以重试的错误页。 */
export function RouteError({ error, reset }: ErrorComponentProps): ReactNode {
  useReportError(error)
  const t = useText()
  const router = useRouter()
  const chunkError = isChunkLoadError(error)
  useEffect(() => {
    if (chunkError) checkNewVersion()
  }, [chunkError])
  if (isForbidden(error)) return <ErrorPage kind="forbidden" />
  if (chunkError) {
    const reload = <Button onClick={() => window.location.reload()}>{t("tenon.version.reload")}</Button>
    return (
      <ErrorPage
        kind="network"
        title={t("tenon.error_page.outdated_title")}
        description={t("tenon.error_page.outdated_description")}
        actions={reload}
      />
    )
  }
  const info = describeError(error)
  if (info.kind === "forbidden" || info.status === 403) return <ErrorPage kind="forbidden" description={info.message} />
  if (info.kind === "not_found" || info.status === 404) return <ErrorPage kind="not_found" description={info.message} />
  const retry = (
    <Button
      onClick={() => {
        reset()
        void router.invalidate()
      }}
    >
      {t("tenon.common.retry")}
    </Button>
  )
  return <ErrorPage kind={info.kind === "network" ? "network" : "server"} actions={retry} requestId={info.requestId} />
}

/** TenantRouteError 显示当前登录身份时用到的最少信息。 */
export interface TenantErrorAccount {
  name?: string
  email?: string
  /** 当前会话是否是代为登录。 */
  impersonation?: boolean
}

/** TenantRouteError 的选项。 */
export interface TenantRouteErrorProps extends ErrorComponentProps {
  /** 当前已登录账号信息；未登录或尚未读到时可省略。 */
  account?: TenantErrorAccount | null
  /** “前往我的工作区”按钮跳转路径（不含 basepath）；默认使用 app.homePath 或 "/"。 */
  workspacesTo?: string
  /** 退出代为登录的异步回调；完成后组件自动刷新会话并重试当前路由。 */
  onExitImpersonation?: () => Promise<void>
}

/** 格式化当前账号的展示文字。 */
function formatTenantAccount(account?: TenantErrorAccount | null): string | undefined {
  if (!account) return undefined
  if (account.name && account.email && account.name !== account.email) {
    return `${account.name} (${account.email})`
  }
  return account.name || account.email || undefined
}

/**
 * 租户布局路由的错误组件：在已登录用户因不属于目标工作区、目标工作区已停用或处于其他工作区代为登录会话而收到 404/403 时，
 * 展示当前账号并提供“切换账号登录”、“前往我的工作区”或“退出代为登录并重试”操作；其余错误委托给 RouteError。
 */
export function TenantRouteError({
  error,
  reset,
  account,
  workspacesTo,
  onExitImpersonation,
}: TenantRouteErrorProps): ReactNode {
  useReportError(error)
  const app = useApp()
  const signedIn = useSignedIn()
  const t = useText()
  const router = useRouter()
  const locationHref = useRouterState({ select: (s) => s.location.href })
  const [exiting, setExiting] = useState(false)
  const [exitError, setExitError] = useState<string>()

  const info = describeError(error)
  const forbidden = isForbidden(error) || info.kind === "forbidden" || info.status === 403
  const notFound = !forbidden && (info.kind === "not_found" || info.status === 404)

  if ((!signedIn && !account) || (!forbidden && !notFound)) {
    return <RouteError error={error} reset={reset} />
  }

  const accountLabel = formatTenantAccount(account)
  const workspacesHref = workspacesTo ?? app.homePath ?? "/"
  const switchHref = loginUrl(app.loginPath, { redirect: locationHref, switchAccount: true })

  const handleExitImpersonation = async () => {
    if (!onExitImpersonation) return
    setExiting(true)
    setExitError(undefined)
    try {
      await onExitImpersonation()
      // 清除缓存并重新读取会话：若存在原普通会话则恢复，否则置为未登录由守卫跳往登录页。
      app.queryClient.clear()
      await app.session.refresh()
      reset()
      await router.invalidate()
    } catch (err) {
      setExitError(describeError(err).message ?? t("tenon.error.failed"))
    } finally {
      setExiting(false)
    }
  }

  const isImpersonationBlock = notFound && Boolean(account?.impersonation)
  const title = isImpersonationBlock
    ? t("tenon.tenant_error.impersonation_title")
    : notFound
      ? t("tenon.tenant_error.not_found_title")
      : undefined
  const baseDescription = isImpersonationBlock
    ? t("tenon.tenant_error.impersonation_description")
    : notFound
      ? t("tenon.tenant_error.not_found_description")
      : info.message

  const description = (
    <Stack gap="xs" align="center">
      <span>{baseDescription ?? t("tenon.error_page.forbidden_description")}</span>
      {accountLabel && (
        <Text size="xs" c="dimmed">
          {t("tenon.tenant_error.signed_in_as", { account: accountLabel })}
        </Text>
      )}
      {exitError && (
        <Alert variant="light" color="red" w="100%">
          {exitError}
        </Alert>
      )}
    </Stack>
  )

  const actions =
    account?.impersonation && onExitImpersonation ? (
      <>
        <Button loading={exiting} onClick={() => void handleExitImpersonation()}>
          {t("tenon.tenant_error.exit_impersonation")}
        </Button>
        <Button
          variant="default"
          disabled={exiting}
          onClick={() => {
            void router.navigate({ href: switchHref })
          }}
        >
          {t("tenon.tenant_error.switch_account")}
        </Button>
      </>
    ) : (
      <>
        <Button
          onClick={() => {
            void router.navigate({ href: switchHref })
          }}
        >
          {t("tenon.tenant_error.switch_account")}
        </Button>
        <Button
          variant="default"
          onClick={() => {
            void router.navigate({ href: workspacesHref })
          }}
        >
          {t("tenon.tenant_error.my_workspaces")}
        </Button>
      </>
    )

  return (
    <ErrorPage kind={forbidden ? "forbidden" : "not_found"} title={title} description={description} actions={actions} />
  )
}
