import { Group, Select } from "@mantine/core"
import { useQuery } from "@tanstack/react-query"
import { createFileRoute } from "@tanstack/react-router"
import { ActivityLog, Page, useCan, useT } from "@go-tenon/ui"
import { useState } from "react"
import { kit, tenantApi } from "../../../../api"
import { type LoginEventFilter, LoginLogsTable } from "../../../../components/login-logs-table"

// 工作区审计日志：操作日志与成员登录日志合并为页内标签，均按当前工作区隔离。
export const Route = createFileRoute("/$slug/settings/_workspace/audit")({
  staticData: { title: "nav.audit", icon: "file-text", order: 5, permission: "tenant-settings:manage" },
  component: WorkspaceAuditLogPage,
})

type TargetFilter =
  | ""
  | "tenant"
  | "member"
  | "role"
  | "team"
  | "channel"
  | "contact"
  | "organization"
  | "blocked_ip"
  | "tag"
  | "attribute"
  | "ticket_type"
  | "macro"
  | "automation_rule"
  | "external_group"
  | "settings"

function WorkspaceAuditLogPage() {
  const { slug } = Route.useParams()
  const t = useT()
  const can = useCan()
  const canReadMembers = can("members:read")
  const [targetType, setTargetType] = useState<TargetFilter>("")
  const [memberId, setMemberId] = useState<string>("")
  const [eventFilter, setEventFilter] = useState<LoginEventFilter>("")

  const membersQuery = useQuery({
    ...kit.queries.member.list({ per_page: 100 }),
    enabled: canReadMembers,
  })
  const memberOptions = [
    { value: "", label: t("login_logs.filter_member_all") },
    ...(membersQuery.data?.items ?? []).map((m) => ({
      value: m.id,
      label: m.name ? `${m.name} (${m.email})` : m.email,
    })),
  ]

  return (
    <Page
      title={t("nav.audit")}
      description={t("audit.description")}
      tabs={[
        {
          value: "activity",
          label: t("audit.tab_activity"),
          content: (
            <ActivityLog
              source={{
                key: ["tenant-audit", slug, targetType],
                list: (p) => tenantApi.tenant.auditList({ ...p, target_type: targetType || undefined }),
              }}
              toolbar={
                <Select
                  w={220}
                  aria-label={t("audit.filter_label")}
                  value={targetType}
                  onChange={(v) => setTargetType((v as TargetFilter) ?? "")}
                  allowDeselect={false}
                  data={[
                    { value: "", label: t("audit.filter_all") },
                    { value: "member", label: t("audit.filter_member") },
                    { value: "role", label: t("audit.filter_role") },
                    { value: "team", label: t("audit.filter_team") },
                    { value: "channel", label: t("audit.filter_channel") },
                    { value: "contact", label: t("audit.filter_contact") },
                    { value: "organization", label: t("audit.filter_organization") },
                    { value: "blocked_ip", label: t("audit.filter_blocked_ip") },
                    { value: "tag", label: t("audit.filter_tag") },
                    { value: "attribute", label: t("audit.filter_attribute") },
                    { value: "ticket_type", label: t("audit.filter_ticket_type") },
                    { value: "macro", label: t("audit.filter_macro") },
                    { value: "automation_rule", label: t("audit.filter_automation_rule") },
                    { value: "external_group", label: t("audit.filter_external_group") },
                    { value: "settings", label: t("audit.filter_settings") },
                    { value: "tenant", label: t("audit.filter_tenant") },
                  ]}
                />
              }
            />
          ),
        },
        {
          value: "login",
          label: t("audit.tab_login"),
          content: (
            <LoginLogsTable
              queryKey={["tenant-login-logs", slug, memberId, eventFilter]}
              fetchPage={(p) =>
                tenantApi.tenant.loginLogs({
                  ...p,
                  member_id: memberId || undefined,
                  event: eventFilter || undefined,
                })
              }
              showMember
              toolbar={
                <Group gap="xs" wrap="wrap">
                  {canReadMembers && (
                    <Select
                      w={240}
                      searchable
                      aria-label={t("login_logs.filter_member_label")}
                      value={memberId}
                      onChange={(v) => setMemberId(v ?? "")}
                      allowDeselect={false}
                      data={memberOptions}
                    />
                  )}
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
                </Group>
              }
            />
          ),
        },
      ]}
    />
  )
}
