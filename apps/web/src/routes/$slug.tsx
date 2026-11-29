import { Alert, Button, Group, Stack, Text } from "@mantine/core"
import { useDisclosure } from "@mantine/hooks"
import { spotlight } from "@mantine/spotlight"
import { useQuery, useQueryClient } from "@tanstack/react-query"
import { createFileRoute, type ErrorComponentProps, useNavigate } from "@tanstack/react-router"
import { IconAlertTriangle, IconBell, IconKeyboard, IconRefresh, IconSearch, IconWifiOff } from "@tabler/icons-react"
import {
  CONTEXT_MENU_PRIORITY,
  enterTenant,
  Fill,
  ImageLightbox,
  ImpersonationBanner,
  OperationsMenu,
  RailLayout,
  requireAuth,
  TenantRouteError,
  TimeZoneProvider,
  UserMenu,
  useApp,
  useCan,
  useContextMenuScope,
  useFavicon,
  useMenuBadge,
  useSignedIn,
  useT,
} from "@go-tenon/ui"
import { useEffect, useMemo, useState } from "react"
import { apiKit, kit, tenantApi } from "../api"
import { logout, me } from "../auth"
import { CommandPalette, CommandSearchButton } from "../command-palette"
import { dispatchPushAlert } from "../inbox/alerts"
import { NARROW_QUERY } from "../layout"
import { RealtimeContext, useRealtime, useRealtimeState } from "../realtime"
import { ShortcutsModal } from "../shortcuts-modal"
import { memberStatusColor, StatusControl } from "../status"
import { writeLastWorkspace } from "../workspace"
import { WorkspaceBrand, WorkspaceMenuSection } from "../workspace-switcher"

// 工作区的布局路由：地址 /app/{slug}/ 中的 slug 就是当前工作区。进入时会话身份切换到这个工作区，
// 再读取工作区和成员的权限：不是成员（含 slug 不存在）时是 404，工作区停用时是 403，由 TenantError 显示当前身份与切换账号入口。
export const Route = createFileRoute("/$slug")({
  beforeLoad: async (ctx) => {
    await requireAuth(ctx)
    enterTenant(ctx.context.app, ctx.params.slug)
  },
  loader: () => tenantApi.tenant.current(),
  errorComponent: TenantError,
  component: TenantLayout,
})

// 工作区入口错误处理：404/403 时展示当前登录账号、切换账号登录、前往我的工作区或退出代为登录并重试。
function TenantError(props: ErrorComponentProps) {
  const signedIn = useSignedIn()
  const user = useQuery({ queryKey: ["me"], queryFn: me, enabled: signedIn })
  return (
    <TenantRouteError
      {...props}
      account={
        user.data
          ? { name: user.data.name, email: user.data.email, impersonation: Boolean(user.data.impersonation) }
          : undefined
      }
      workspacesTo="/workspaces"
      onExitImpersonation={logout}
    />
  )
}

function TenantLayout() {
  const tenant = Route.useLoaderData()
  const app = useApp()
  const user = useQuery({ queryKey: ["me"], queryFn: me })
  const site = useQuery(apiKit.queries.site.get())
  useFavicon(tenant.logo_url || site.data?.logo_url || undefined)
  const myStatus = useQuery({ queryKey: ["me", "status", tenant.slug], queryFn: () => tenantApi.member.myStatus() })
  const can = useCan()
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const t = useT()
  const [shortcutsOpened, shortcutsHandlers] = useDisclosure(false)
  const [contextLightbox, setContextLightbox] = useState<{ src: string; alt: string } | null>(null)
  const [exitingImpersonation, setExitingImpersonation] = useState(false)

  // 工作区级上下文菜单作用域：空白处提供极简应用兜底菜单，图片原语联动全局灯箱预览。
  const contextMenuScope = useMemo(
    () => ({
      onInspectImage: (src: string, alt: string) => setContextLightbox({ src, alt }),
      fallback: () => [
        {
          id: "workspace.fallback",
          priority: CONTEXT_MENU_PRIORITY.workspace,
          entries: [
            {
              type: "item" as const,
              id: "workspace.command_palette",
              label: t("context_menu.command_palette"),
              icon: <IconSearch size={15} stroke={1.6} />,
              shortcut: "Mod+K",
              onSelect: () => spotlight.open(),
            },
            {
              type: "item" as const,
              id: "workspace.refresh",
              label: t("context_menu.refresh_view"),
              icon: <IconRefresh size={15} stroke={1.6} />,
              onSelect: () => void queryClient.invalidateQueries(),
            },
            {
              type: "item" as const,
              id: "workspace.shortcuts",
              label: t("context_menu.shortcuts"),
              icon: <IconKeyboard size={15} stroke={1.6} />,
              shortcut: "?",
              onSelect: () => shortcutsHandlers.open(),
            },
          ],
        },
      ],
    }),
    [queryClient, shortcutsHandlers, t],
  )
  useContextMenuScope(contextMenuScope)
  const [notifDismissed, setNotifDismissed] = useState(
    () => typeof window !== "undefined" && localStorage.getItem("agents-desk:notif-prompt-dismissed") === "1",
  )
  const [notifPermission, setNotifPermission] = useState<NotificationPermission | "unsupported">(() =>
    typeof Notification === "undefined" ? "unsupported" : Notification.permission,
  )
  const impersonation = user.data?.impersonation

  // 普通成员进入工作区后记录为上次访问的工作区，供下次打开 /app/ 直接进入；代为登录不覆写该记录。
  useEffect(() => {
    if (!user.data || impersonation) return
    writeLastWorkspace(app, user.data.id, tenant.slug)
  }, [app, impersonation, tenant.slug, user.data])

  // 在线心跳：成员处于在线状态且页签可见时每 60 秒保活一次，切回前台立即同步一次。
  const isOnline = myStatus.data?.status === "online"
  useEffect(() => {
    if (impersonation || !isOnline) return
    const ping = () => {
      if (typeof document !== "undefined" && document.visibilityState === "hidden") return
      void tenantApi.member.heartbeat().catch(() => {
        // 心跳为尽力而为的保活请求，失败后等待下个周期
      })
    }
    const timer = setInterval(ping, 60_000)
    const onVisible = () => {
      if (document.visibilityState === "visible") ping()
    }
    document.addEventListener("visibilitychange", onVisible)
    return () => {
      clearInterval(timer)
      document.removeEventListener("visibilitychange", onVisible)
    }
  }, [impersonation, isOnline])

  // 退出代为登录：撤销当前代登令牌并清除独立的 __Host-impersonation cookie，然后回到管理员端。
  const exitImpersonation = async () => {
    setExitingImpersonation(true)
    try {
      await logout()
      window.location.assign("/admin/tenants")
    } finally {
      setExitingImpersonation(false)
    }
  }

  // 实时推送：会话有变化时刷新收件箱、聊天或工单数据，命中提醒时按通知偏好播放提示音或弹桌面通知；
  // 一级图标栏分别为收件箱、聊天、工单展示各自独立的未读角标，浏览器标签页展示三者之和（严格守恒）。
  const centrifuge = useRealtime(tenant.slug, tenant.id, user.data?.id, ({ type, id, alert }) => {
    dispatchPushAlert({
      slug: tenant.slug,
      kind: type,
      conversationId: id,
      alert,
      settings: user.data?.notifications,
      t,
      onOpen: (convId) => {
        if (type === "chat") {
          void navigate({ to: "/$slug/chat/$id", params: { slug: tenant.slug, id: convId } })
          return
        }
        if (type === "ticket") {
          void navigate({
            to: "/$slug/tickets/$id",
            params: { slug: tenant.slug, id: convId },
            search: { box: "all", status: "unresolved" },
          })
          return
        }
        void navigate({
          to: "/$slug/inbox/$id",
          params: { slug: tenant.slug, id: convId },
          search: { box: "all", status: "open", sort: "waiting" },
        })
      },
    })
  })
  const inbox = useQuery({ ...kit.queries.conversation.inbox(), enabled: can("conversations:read") })
  const unread = inbox.data?.unread
  useMenuBadge("/$slug/inbox", inbox.data?.service_unread)
  useMenuBadge("/$slug/chat", inbox.data?.chat_unread)
  useMenuBadge("/$slug/tickets", inbox.data?.ticket_unread)

  const realtimeState = useRealtimeState(centrifuge)
  const showRealtimeBanner =
    realtimeState.offline ||
    (Boolean(user.data?.id) &&
      realtimeState.everConnected &&
      (realtimeState.status === "disconnected" || realtimeState.reconnectingLong))

  const notifPref = user.data?.notifications
  const browserNotifWanted = Boolean(notifPref?.assigned.browser || notifPref?.new_message.browser || notifPref?.mention.browser)
  const showNotifPrompt = !impersonation && browserNotifWanted && notifPermission === "default" && !notifDismissed

  const requestDesktopNotif = async () => {
    if (typeof Notification === "undefined") return
    const result = await Notification.requestPermission()
    setNotifPermission(result)
  }
  const dismissNotifPrompt = () => {
    setNotifDismissed(true)
    if (typeof window !== "undefined") {
      localStorage.setItem("agents-desk:notif-prompt-dismissed", "1")
    }
  }

  const banners: React.ReactNode[] = []
  if (impersonation && user.data) {
    banners.push(
      <ImpersonationBanner
        key="impersonation"
        target={user.data.name}
        actor={impersonation.actor_name || undefined}
        tenant={tenant.name}
        readOnly={impersonation.read_only}
        exiting={exitingImpersonation}
        onExit={exitImpersonation}
      />,
    )
  }
  if (showRealtimeBanner) {
    const severe = realtimeState.offline || realtimeState.status === "disconnected"
    banners.push(
      <Alert
        key="realtime"
        variant="light"
        color={severe ? "red" : "yellow"}
        radius={0}
        py={6}
        px="md"
        icon={severe ? <IconWifiOff size={16} /> : <IconAlertTriangle size={16} />}
      >
        <Group justify="space-between" gap="sm" wrap="wrap">
          <Text size="xs">
            {realtimeState.offline
              ? t("layout.realtime_offline")
              : realtimeState.status === "connecting"
                ? t("layout.realtime_reconnecting")
                : t("layout.realtime_disconnected")}
          </Text>
          {!realtimeState.offline && realtimeState.status === "disconnected" && (
            <Button size="compact-xs" variant="light" color="red" onClick={realtimeState.reconnect}>
              {t("layout.realtime_reconnect")}
            </Button>
          )}
        </Group>
      </Alert>,
    )
  }
  if (showNotifPrompt) {
    banners.push(
      <Alert key="notif-prompt" variant="light" color="bright-blue" radius={0} py={6} px="md" icon={<IconBell size={16} />}>
        <Group justify="space-between" gap="sm" wrap="wrap">
          <Text size="xs">{t("notifications_prompt.text")}</Text>
          <Group gap={6} wrap="nowrap">
            <Button size="compact-xs" variant="light" color="bright-blue" onClick={() => void requestDesktopNotif()}>
              {t("notifications_prompt.allow")}
            </Button>
            <Button size="compact-xs" variant="subtle" color="gray" onClick={dismissNotifPrompt}>
              {t("notifications_prompt.dismiss")}
            </Button>
          </Group>
        </Group>
      </Alert>,
    )
  }

  // 左上角展示当前工作区标识，左侧图标栏底部固定展示统一设置入口，
  // 左下角个人菜单承接切换工作区、主题、在线状态与退出登录。
  const settings = `/${tenant.slug}/settings`
  const statusColor = myStatus.data ? memberStatusColor[myStatus.data.status] : undefined

  return (
    <TimeZoneProvider zone={user.data?.time_zone}>
      <RealtimeContext.Provider value={centrifuge}>
        <RailLayout
          title={tenant.name}
          titleBadge={unread}
          logo={<WorkspaceBrand tenant={tenant} />}
          settings={settings}
          navWidth={200}
          compactQuery={NARROW_QUERY}
          railTop={<CommandSearchButton />}
          railBottom={<OperationsMenu />}
          banner={banners.length > 0 ? <Stack gap={0}>{banners}</Stack> : undefined}
          user={
            <UserMenu
              name={user.data?.name}
              email={user.data?.email}
              avatar={user.data?.avatar_url || undefined}
              statusColor={statusColor}
              position="right-end"
              logout={logout}
            />
          }
        />
        <CommandPalette slug={tenant.slug} impersonation={Boolean(impersonation)} onShowShortcuts={shortcutsHandlers.open} />
        <ShortcutsModal opened={shortcutsOpened} onClose={shortcutsHandlers.close} onToggle={shortcutsHandlers.toggle} />
        <ImageLightbox
          src={contextLightbox?.src ?? null}
          filename={contextLightbox?.alt || undefined}
          onClose={() => setContextLightbox(null)}
        />
        {/* 个人菜单中切换当前工作区与我在这个工作区的在线状态 */}
        <Fill name="user-menu">
          <WorkspaceMenuSection tenant={tenant} impersonation={Boolean(impersonation)} />
          <div className="tn-menu-section">
            <StatusControl />
          </div>
        </Fill>
      </RealtimeContext.Provider>
    </TimeZoneProvider>
  )
}
