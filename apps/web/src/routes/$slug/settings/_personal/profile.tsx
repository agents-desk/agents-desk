import { Alert, Select, Skeleton, Stack, Text } from "@mantine/core"
import { useQuery, useQueryClient } from "@tanstack/react-query"
import { createFileRoute } from "@tanstack/react-router"
import { Page, TwoFactorSettings, useT } from "@go-tenon/ui"
import { useState } from "react"
import { api, apiKit } from "../../../../api"
import { me } from "../../../../auth"
import { type LoginEventFilter, LoginLogsTable } from "../../../../components/login-logs-table"
import { NotificationsForm } from "../../../../notifications"
import { PreferencesForm } from "../../../../preferences"
import { BasicProfileForm, PasswordForm } from "../../../../profile"

// 个人设置：基本资料、修改密码、两步认证、偏好设置、通知与个人登录记录合并为页内标签，属于账号全局设置。
export const Route = createFileRoute("/$slug/settings/_personal/profile")({
  staticData: { title: "nav.account", icon: "user", order: 0 },
  component: AccountSettings,
})

function PersonalTwoFactorTab() {
  const t = useT()
  const queryClient = useQueryClient()
  const profile = useQuery({ queryKey: ["me"], queryFn: me })
  const statusQuery = useQuery(apiKit.queries.auth.twoFactorStatus())

  if (profile.isPending || statusQuery.isPending || !statusQuery.data) {
    return <Skeleton height={160} radius="md" />
  }

  return (
    <TwoFactorSettings
      status={statusQuery.data}
      setup={api.auth.twoFactorSetup}
      confirm={api.auth.twoFactorConfirm}
      rotateStart={api.auth.twoFactorRotateStart}
      rotateConfirm={api.auth.twoFactorRotateConfirm}
      regenerateCodes={api.auth.twoFactorRecoveryCodes}
      disable={api.auth.twoFactorDisable}
      onChange={() => queryClient.invalidateQueries({ queryKey: apiKit.queries.auth.twoFactorStatus().queryKey })}
      readOnlyNotice={
        profile.data?.impersonation ? (
          <Alert color="yellow" variant="light">
            {t("profile.two_factor_impersonation_notice")}
          </Alert>
        ) : undefined
      }
    />
  )
}

function PersonalLoginLogsTab() {
  const t = useT()
  const profile = useQuery({ queryKey: ["me"], queryFn: me })
  const [eventFilter, setEventFilter] = useState<LoginEventFilter>("")

  if (profile.isPending) {
    return null
  }
  if (profile.data?.impersonation) {
    return (
      <Alert color="yellow" variant="light">
        {t("login_logs.impersonation_notice")}
      </Alert>
    )
  }

  return (
    <Stack gap="md">
      <Text size="sm" c="dimmed">
        {t("login_logs.personal_description")}
      </Text>
      <LoginLogsTable
        queryKey={["my-login-logs", eventFilter]}
        fetchPage={(p) => api.auth.loginLogs({ ...p, event: eventFilter || undefined })}
        toolbar={
          <Select
            w={180}
            aria-label={t("login_logs.filter_event_label")}
            value={eventFilter}
            onChange={(v) => setEventFilter((v as LoginEventFilter) ?? "")}
            allowDeselect={false}
            data={[
              { value: "", label: t("login_logs.filter_event_all") },
              { value: "signed_in", label: t("login_logs.filter_event_signed_in") },
              { value: "sign_in_failed", label: t("login_logs.filter_event_sign_in_failed") },
              { value: "signed_out", label: t("login_logs.filter_event_signed_out") },
              { value: "password_reset", label: t("login_logs.filter_event_password_reset") },
              { value: "two_factor_enabled", label: t("login_logs.filter_event_two_factor_enabled") },
              { value: "two_factor_disabled", label: t("login_logs.filter_event_two_factor_disabled") },
            ]}
          />
        }
      />
    </Stack>
  )
}

function AccountSettings() {
  const t = useT()
  return (
    <Page
      title={t("nav.account")}
      tabs={[
        { value: "basic", label: t("profile.tab_basic"), content: <BasicProfileForm /> },
        { value: "password", label: t("profile.tab_password"), content: <PasswordForm /> },
        { value: "two-factor", label: t("profile.tab_two_factor"), content: <PersonalTwoFactorTab /> },
        { value: "preferences", label: t("nav.preferences"), content: <PreferencesForm /> },
        {
          value: "notifications",
          label: t("nav.notifications"),
          content: (
            <Stack gap="md">
              <Text size="sm" c="dimmed">
                {t("notifications_page.description")}
              </Text>
              <NotificationsForm />
            </Stack>
          ),
        },
        { value: "login-logs", label: t("profile.tab_login_logs"), content: <PersonalLoginLogsTab /> },
      ]}
    />
  )
}
