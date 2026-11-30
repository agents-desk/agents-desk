import type { LoginItem } from "@agents-desk/client/api"
import { Alert, Badge, Button, Stack, Text, Tooltip } from "@mantine/core"
import { useQuery } from "@tanstack/react-query"
import { type Column, DataTable, localListState, useFormatDateTime, useT } from "@go-tenon/ui"
import { type ReactNode, useState } from "react"

export type LoginEventFilter =
  | ""
  | "signed_in"
  | "sign_in_failed"
  | "signed_out"
  | "password_reset"
  | "two_factor_enabled"
  | "two_factor_disabled"

interface LoginLogsPage {
  items: LoginItem[]
  total: number
  page: number
  per_page: number
}

interface LoginLogsTableProps {
  queryKey: readonly unknown[]
  fetchPage: (params: { page: number; per_page: number }) => Promise<LoginLogsPage>
  showMember?: boolean
  toolbar?: ReactNode
}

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

/** LoginLogsTable 以固定分页表格展示工作区成员或本人账号的认证与登录记录。 */
export function LoginLogsTable({ queryKey, fetchPage, showMember = false, toolbar }: LoginLogsTableProps): ReactNode {
  const t = useT()
  const formatDateTime = useFormatDateTime()
  const [page, setPage] = useState(1)
  const [perPage, setPerPage] = useState(20)
  const [prevKey, setPrevKey] = useState(() => JSON.stringify(queryKey))
  const serializedKey = JSON.stringify(queryKey)
  if (serializedKey !== prevKey) {
    setPrevKey(serializedKey)
    if (page !== 1) setPage(1)
  }

  const query = useQuery({
    queryKey: [...queryKey, page, perPage],
    queryFn: () => fetchPage({ page, per_page: perPage }),
  })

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
  ]

  if (showMember) {
    columns.push({
      accessor: "subject_name",
      title: t("login_logs.col_member"),
      noWrap: true,
      render: (item) => (
        <Stack gap={0}>
          <Text size="sm" fw={500}>
            {item.subject_name || item.identifier || "-"}
          </Text>
          {item.subject_name && item.identifier && (
            <Text size="xs" c="dimmed">
              {item.identifier}
            </Text>
          )}
        </Stack>
      ),
    })
  }

  columns.push(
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
  )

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
