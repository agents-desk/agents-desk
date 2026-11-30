import type { LoginItem } from "@agents-desk/client/admin"
import { Alert, Badge, Box, Button, Group, SegmentedControl, Select, Stack, Text, TextInput, Tooltip } from "@mantine/core"
import { useDebouncedValue } from "@mantine/hooks"
import { useQuery } from "@tanstack/react-query"
import { createFileRoute } from "@tanstack/react-router"
import { ActivityLog, type Column, DataTable, localListState, Page, useFormatDateTime, useT } from "@go-tenon/ui"
import { useState } from "react"
import { api } from "../../../api"

// 平台审计日志：操作日志与全平台登录日志合并为页内标签，均要求 audit:read 权限。
export const Route = createFileRoute("/_app/ops/audit")({
  staticData: { title: "nav.audit", icon: "file-text", order: 7, permission: "audit:read" },
  component: AuditLog,
})

type TargetFilter = "" | "tenant" | "platform_admin" | "member" | "settings" | "feature"
type SubjectFilter = "" | "member" | "platform_admin"
type LoginEventFilter =
  | ""
  | "signed_in"
  | "sign_in_failed"
  | "signed_out"
  | "password_reset"
  | "two_factor_enabled"
  | "two_factor_disabled"

/** eventColor 返回认证事件对应的 Mantine 状态预设色。 */
function eventColor(event: string): string {
  switch (event) {
    case "signed_in":
      return "green"
    case "sign_in_failed":
      return "red"
    case "signed_out":
      return "gray"
    default:
      return "bright-blue"
  }
}

function PlatformLoginLogsTab() {
  const t = useT()
  const formatDateTime = useFormatDateTime()
  const [subjectType, setSubjectType] = useState<SubjectFilter>("")
  const [eventFilter, setEventFilter] = useState<LoginEventFilter>("")
  const [search, setSearch] = useState("")
  const [ip, setIp] = useState("")
  const [debouncedSearch] = useDebouncedValue(search.trim(), 250)
  const [debouncedIp] = useDebouncedValue(ip.trim(), 250)
  const [page, setPage] = useState(1)
  const [perPage, setPerPage] = useState(20)

  const filterKey = `${subjectType}|${eventFilter}|${debouncedSearch}|${debouncedIp}`
  const [prevFilterKey, setPrevFilterKey] = useState(filterKey)
  if (filterKey !== prevFilterKey) {
    setPrevFilterKey(filterKey)
    if (page !== 1) setPage(1)
  }

  const query = useQuery({
    queryKey: ["admin-login-logs", subjectType, eventFilter, debouncedSearch, debouncedIp, page, perPage],
    queryFn: () =>
      api.audit.loginLogs({
        page,
        per_page: perPage,
        subject_type: subjectType || undefined,
        event: eventFilter || undefined,
        q: debouncedSearch || undefined,
        ip: debouncedIp || undefined,
      }),
  })

  const toolbar = (
    <Group gap="xs" wrap="wrap">
      <SegmentedControl
        value={subjectType}
        onChange={(v) => setSubjectType(v as SubjectFilter)}
        data={[
          { value: "", label: t("login_logs.filter_subject_all") },
          { value: "member", label: t("login_logs.filter_subject_member") },
          { value: "platform_admin", label: t("login_logs.filter_subject_admin") },
        ]}
      />
      <Select
        w={170}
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
      <TextInput
        w={200}
        value={search}
        onChange={(e) => setSearch(e.currentTarget.value)}
        placeholder={t("login_logs.filter_q_placeholder")}
      />
      <TextInput
        w={150}
        value={ip}
        onChange={(e) => setIp(e.currentTarget.value)}
        placeholder={t("login_logs.filter_ip_placeholder")}
      />
    </Group>
  )

  if (query.error) {
    return (
      <Stack gap="sm">
        {toolbar}
        <Alert color="red" variant="light" title={t("login_logs.load_failed")}>
          <Button size="xs" variant="default" mt="xs" onClick={() => void query.refetch()}>
            {t("common.retry")}
          </Button>
        </Alert>
      </Stack>
    )
  }

  const columns: Column<LoginItem>[] = [
    {
      accessor: "created_at",
      title: t("login_logs.col_time"),
      noWrap: true,
      width: 156,
      render: (item) => (
        <Text span size="sm" c="dimmed" style={{ fontVariantNumeric: "tabular-nums" }}>
          {formatDateTime(item.created_at)}
        </Text>
      ),
    },
    {
      accessor: "subject_name",
      title: t("login_logs.col_account"),
      render: (item) => (
        <Stack gap={2}>
          <Group gap={6} wrap="nowrap">
            <Badge size="xs" variant="light" color={item.subject_type === "platform_admin" ? "deep-orange" : "bright-blue"}>
              {item.subject_type === "platform_admin" ? t("login_logs.subject_admin") : t("login_logs.subject_member")}
            </Badge>
            <Text size="sm" fw={500} c={item.subject_name ? undefined : "dimmed"}>
              {item.subject_name || t("login_logs.unknown_account")}
            </Text>
          </Group>
          {item.identifier && (
            <Text size="xs" c="dimmed">
              {item.identifier}
            </Text>
          )}
        </Stack>
      ),
    },
    {
      accessor: "event",
      title: t("login_logs.col_event"),
      noWrap: true,
      width: 132,
      render: (item) => (
        <Badge size="sm" variant="light" color={eventColor(item.event)}>
          {item.event_label}
        </Badge>
      ),
    },
    {
      accessor: "method_label",
      title: t("login_logs.col_method"),
      noWrap: true,
      width: 110,
      render: (item) => (
        <Text span size="sm" c={item.method_label ? undefined : "dimmed"}>
          {item.method_label || "-"}
        </Text>
      ),
    },
    {
      accessor: "reason_label",
      title: t("login_logs.col_reason"),
      render: (item) => (
        <Text span size="sm" c={item.reason_label ? "red" : "dimmed"}>
          {item.reason_label || "-"}
        </Text>
      ),
    },
    {
      accessor: "ip",
      title: t("login_logs.col_client"),
      render: (item) => (
        <Stack gap={0} maw={260}>
          <Text span size="sm" style={{ fontVariantNumeric: "tabular-nums" }}>
            {item.ip || "-"}
          </Text>
          {item.user_agent && (
            <Tooltip label={item.user_agent} multiline maw={360} withArrow>
              <Text size="xs" c="dimmed" truncate="end">
                {item.user_agent}
              </Text>
            </Tooltip>
          )}
        </Stack>
      ),
    },
  ]

  return (
    <DataTable
      records={query.data?.items ?? []}
      total={query.data?.total ?? 0}
      loading={query.isLoading}
      list={localListState(page, perPage, setPage, setPerPage)}
      columns={columns}
      toolbar={toolbar}
      empty={t("login_logs.empty")}
    />
  )
}

function AuditLog() {
  const t = useT()
  const [targetType, setTargetType] = useState<TargetFilter>("")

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
                key: ["audit", targetType],
                list: (p) => api.audit.list({ ...p, target_type: targetType || undefined }),
              }}
              toolbar={
                <Box style={{ overflowX: "auto", maxWidth: "100%" }}>
                  <SegmentedControl
                    value={targetType}
                    onChange={(v) => setTargetType(v as TargetFilter)}
                    data={[
                      { value: "", label: t("audit.filter.all") },
                      { value: "tenant", label: t("audit.filter.tenant") },
                      { value: "platform_admin", label: t("audit.filter.platform_admin") },
                      { value: "member", label: t("audit.filter.member") },
                      { value: "settings", label: t("audit.filter.settings") },
                      { value: "feature", label: t("audit.filter.feature") },
                    ]}
                  />
                </Box>
              }
            />
          ),
        },
        {
          value: "login",
          label: t("audit.tab_login"),
          content: <PlatformLoginLogsTab />,
        },
      ]}
    />
  )
}
