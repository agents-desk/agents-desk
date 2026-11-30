import { Skeleton } from "@mantine/core"
import { useQuery, useQueryClient } from "@tanstack/react-query"
import { createFileRoute } from "@tanstack/react-router"
import { Page, TwoFactorSettings, useT } from "@go-tenon/ui"
import { api, kit } from "../../api"
import { BasicProfileForm, ChangePasswordForm } from "../../profile"

// 个人资料：从头像菜单进入，不出现在侧栏菜单中。
export const Route = createFileRoute("/_app/profile")({
  staticData: { title: "nav.profile", menu: false },
  component: Profile,
})

function AdminTwoFactorTab() {
  const queryClient = useQueryClient()
  const statusQuery = useQuery(kit.queries.auth.twoFactorStatus())
  if (statusQuery.isPending || !statusQuery.data) {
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
      onChange={() => queryClient.invalidateQueries({ queryKey: kit.queries.auth.twoFactorStatus().queryKey })}
    />
  )
}

function Profile() {
  const t = useT()
  return (
    <Page
      title={t("nav.profile")}
      tabs={[
        { value: "basic", label: t("profile.tab_basic"), content: <BasicProfileForm /> },
        { value: "password", label: t("profile.tab_password"), content: <ChangePasswordForm /> },
        { value: "two-factor", label: t("profile.tab_two_factor"), content: <AdminTwoFactorTab /> },
      ]}
    />
  )
}
