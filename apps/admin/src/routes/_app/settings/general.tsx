import type { FileAttachmentPolicy } from "@agents-desk/client/admin"
import { type ErrorInfo, uploadFile } from "@go-tenon/client"
import {
  Alert,
  Button,
  Card,
  Divider,
  Group,
  NumberInput,
  Paper,
  SimpleGrid,
  Skeleton,
  Stack,
  Switch,
  Text,
  TextInput,
  Title,
} from "@mantine/core"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { createFileRoute } from "@tanstack/react-router"
import {
  applyServerErrors,
  AvatarField,
  type FieldInput,
  FormError,
  notifyError,
  notifySuccess,
  Page,
  SecretInput,
  SettingsForm,
  useSchemaForm,
  useT,
} from "@go-tenon/ui"
import { type FormEvent, useEffect, useState } from "react"
import { api, kit } from "../../../api"
import { generalSettings, mailSettings } from "../../../resources"

// 系统设置：通过框架的 SettingsPage 把常规设置和邮件服务（Resend）合并为多标签页，字段和校验来自 Go 声明。
export const Route = createFileRoute("/_app/settings/general")({
  staticData: { title: "nav.general_settings", icon: "settings", order: 6, permission: "platform-settings:manage" },
  component: GeneralSettingsPage,
})

// Resend API Key 使用框架的 SecretInput（默认掩码，可切换显示）。
const APIKeyField: FieldInput = ({ field, label, value, onChange, error, disabled }) => (
  <SecretInput
    label={label}
    placeholder="re_..."
    required={field.required}
    error={error}
    disabled={disabled}
    value={(value as string) ?? ""}
    onChange={(e) => onChange?.(e.currentTarget.value)}
  />
)

// LogoField 上传平台 Logo 为临时文件并回填 logo_file_id，保存表单后服务端正式确认并同步至公开站点信息。
const LogoField: FieldInput = ({ label, value, onChange, error }) => {
  const t = useT()
  const site = useQuery(kit.queries.site.get())
  const general = useQuery(kit.queries.general.settingsGet())
  const [previews, setPreviews] = useState<Record<string, string>>({})

  const fileId = typeof value === "string" ? value : ""
  const preview = fileId
    ? (previews[fileId] ?? (fileId === general.data?.logo_file_id ? site.data?.logo_url : undefined))
    : undefined

  return (
    <AvatarField
      label={label}
      name={site.data?.site_name ?? "A"}
      previewUrl={preview}
      size={56}
      radius="md"
      onUpload={(file) => uploadFile(file, api.file)}
      onChange={({ id, url }) => {
        if (id && url) {
          setPreviews((prev) => ({ ...prev, [id]: url }))
        }
        onChange?.(id)
      }}
      hint={t("settings.logo_hint")}
      error={error}
    />
  )
}

// RequireAdminTwoFactorField 渲染管理员端强制两步认证开关与说明文字。
const RequireAdminTwoFactorField: FieldInput = ({ label, value, onChange, disabled }) => {
  const t = useT()
  return (
    <Switch
      label={label}
      description={t("settings.require_admin_two_factor_hint")}
      checked={Boolean(value)}
      disabled={disabled}
      onChange={(e) => onChange?.(e.currentTarget.checked)}
    />
  )
}

// RequireMemberTwoFactorField 渲染工作区端强制两步认证开关与说明文字。
const RequireMemberTwoFactorField: FieldInput = ({ label, value, onChange, disabled }) => {
  const t = useT()
  return (
    <Switch
      label={label}
      description={t("settings.require_member_two_factor_hint")}
      checked={Boolean(value)}
      disabled={disabled}
      onChange={(e) => onChange?.(e.currentTarget.checked)}
    />
  )
}

function MailTestCard() {
  const t = useT()
  const [to, setTo] = useState("")
  const send = useMutation({
    mutationFn: (recipient: string) => api.mail.settingsTest({ to: recipient || undefined }),
    onSuccess: (res) => notifySuccess(t("settings.mail_test_sent", { to: res.to })),
    onError: (err) => notifyError(err),
  })
  const onSubmit = (e: FormEvent) => {
    e.preventDefault()
    send.mutate(to.trim())
  }
  return (
    <Paper withBorder p="md" radius="md">
      <form onSubmit={onSubmit} noValidate>
        <Stack gap="sm">
          <div>
            <Title order={5}>{t("settings.mail_test_title")}</Title>
            <Text size="xs" c="dimmed" mt={4}>
              {t("settings.mail_test_description")}
            </Text>
          </div>
          <Group align="flex-end" gap="sm" wrap="wrap">
            <TextInput
              type="email"
              label={t("settings.mail_test_to")}
              placeholder={t("settings.mail_test_to_placeholder")}
              value={to}
              onChange={(e) => setTo(e.currentTarget.value)}
              style={{ flex: 1, minWidth: 240 }}
            />
            <Button type="submit" variant="default" loading={send.isPending}>
              {t("settings.mail_test_submit")}
            </Button>
          </Group>
        </Stack>
      </form>
    </Paper>
  )
}

const emptyAttachmentPolicy: FileAttachmentPolicy = {
  max_attachments: 10,
  image_max_mb: 10,
  audio_max_mb: 15,
  file_max_mb: 20,
  video_max_mb: 50,
  visitor_max_mb: 20,
}

function AttachmentsSettingsCard() {
  const t = useT()
  const queryClient = useQueryClient()
  const query = useQuery(kit.queries.attachments.settingsGet())
  const [formError, setFormError] = useState<ErrorInfo>()
  const form = useSchemaForm<FileAttachmentPolicy>({
    schema: kit.schemas.attachments.settingsUpdate,
    initialValues: emptyAttachmentPolicy,
  })
  const { initialize, isDirty } = form

  useEffect(() => {
    if (!query.data || isDirty()) return
    initialize({
      max_attachments: query.data.max_attachments,
      image_max_mb: query.data.image_max_mb,
      audio_max_mb: query.data.audio_max_mb,
      file_max_mb: query.data.file_max_mb,
      video_max_mb: query.data.video_max_mb,
      visitor_max_mb: query.data.visitor_max_mb,
    })
  }, [query.data, initialize, isDirty])

  const save = useMutation({
    mutationFn: (body: FileAttachmentPolicy) => api.attachments.settingsUpdate(body),
    onSuccess: (saved) => {
      setFormError(undefined)
      queryClient.setQueryData(kit.queries.attachments.settingsGet().queryKey, saved)
      void queryClient.invalidateQueries({ queryKey: kit.queries.site.get().queryKey })
      form.resetDirty({
        max_attachments: saved.max_attachments,
        image_max_mb: saved.image_max_mb,
        audio_max_mb: saved.audio_max_mb,
        file_max_mb: saved.file_max_mb,
        video_max_mb: saved.video_max_mb,
        visitor_max_mb: saved.visitor_max_mb,
      })
      notifySuccess(t("settings.attachments_saved"))
    },
    onError: (err) => {
      setFormError(applyServerErrors(form, err))
    },
  })

  if (query.isPending) {
    return (
      <Card>
        <Stack gap="md">
          <Skeleton h={48} />
          <Skeleton h={56} />
          <Skeleton h={56} />
        </Stack>
      </Card>
    )
  }

  if (query.isError || !query.data) {
    return (
      <Card>
        <Alert color="red" variant="light" title={t("settings.attachments_load_failed")} role="alert">
          <Button size="xs" variant="default" mt="xs" onClick={() => void query.refetch()}>
            {t("common.retry")}
          </Button>
        </Alert>
      </Card>
    )
  }

  const serverMaxMB = query.data.server_max_upload_mb
  const sizeMax = serverMaxMB > 0 ? serverMaxMB : 1024
  const v = form.values
  const numVal = (raw: string | number, fallback: number) => (typeof raw === "number" && Number.isFinite(raw) ? raw : fallback)
  const cap = (n: number) => Math.min(n, v.visitor_max_mb, sizeMax)

  return (
    <Card>
      <form
        onSubmit={form.onSubmit((values) => {
          setFormError(undefined)
          save.mutate(values)
        })}
        noValidate
      >
        <Stack gap="lg">
          <Text size="sm" c="dimmed">
            {t("settings.attachments_description")}
          </Text>

          {serverMaxMB > 0 && (
            <Alert color="bright-blue" variant="light">
              <Text size="sm">{t("settings.attachments_server_cap", { max_mb: serverMaxMB })}</Text>
            </Alert>
          )}

          <FormError error={formError} />

          <Stack gap="sm">
            <div>
              <Title order={5}>{t("settings.attachments_global_title")}</Title>
              <Text size="xs" c="dimmed" mt={4}>
                {t("settings.attachments_global_desc")}
              </Text>
            </div>
            <SimpleGrid cols={{ base: 1, sm: 2 }} spacing="md">
              <NumberInput
                label={t("settings.attachments_max_count")}
                description={t("settings.attachments_max_count_hint")}
                min={1}
                max={50}
                allowDecimal={false}
                value={v.max_attachments}
                onChange={(raw) => form.setFieldValue("max_attachments", numVal(raw, 1))}
                error={form.errors.max_attachments}
              />
              <NumberInput
                label={t("settings.attachments_image_max_mb")}
                min={1}
                max={sizeMax}
                allowDecimal={false}
                value={v.image_max_mb}
                onChange={(raw) => form.setFieldValue("image_max_mb", numVal(raw, 1))}
                error={form.errors.image_max_mb}
              />
              <NumberInput
                label={t("settings.attachments_audio_max_mb")}
                min={1}
                max={sizeMax}
                allowDecimal={false}
                value={v.audio_max_mb}
                onChange={(raw) => form.setFieldValue("audio_max_mb", numVal(raw, 1))}
                error={form.errors.audio_max_mb}
              />
              <NumberInput
                label={t("settings.attachments_file_max_mb")}
                min={1}
                max={sizeMax}
                allowDecimal={false}
                value={v.file_max_mb}
                onChange={(raw) => form.setFieldValue("file_max_mb", numVal(raw, 1))}
                error={form.errors.file_max_mb}
              />
              <NumberInput
                label={t("settings.attachments_video_max_mb")}
                min={1}
                max={sizeMax}
                allowDecimal={false}
                value={v.video_max_mb}
                onChange={(raw) => form.setFieldValue("video_max_mb", numVal(raw, 1))}
                error={form.errors.video_max_mb}
              />
            </SimpleGrid>
          </Stack>

          <Divider />

          <Stack gap="sm">
            <div>
              <Title order={5}>{t("settings.attachments_visitor_title")}</Title>
              <Text size="xs" c="dimmed" mt={4}>
                {t("settings.attachments_visitor_desc")}
              </Text>
            </div>
            <SimpleGrid cols={{ base: 1, sm: 2 }} spacing="md">
              <NumberInput
                label={t("settings.attachments_visitor_max_mb")}
                min={1}
                max={sizeMax}
                allowDecimal={false}
                value={v.visitor_max_mb}
                onChange={(raw) => form.setFieldValue("visitor_max_mb", numVal(raw, 1))}
                error={form.errors.visitor_max_mb}
              />
            </SimpleGrid>
            <Text size="xs" c="dimmed">
              {t("settings.attachments_visitor_effective", {
                image: cap(v.image_max_mb),
                audio: cap(v.audio_max_mb),
                file: cap(v.file_max_mb),
                video: cap(v.video_max_mb),
              })}
            </Text>
          </Stack>

          <Group justify="flex-end">
            <Button type="submit" loading={save.isPending} disabled={!form.isDirty()}>
              {t("common.save")}
            </Button>
          </Group>
        </Stack>
      </form>
    </Card>
  )
}

function GeneralSettingsPage() {
  const t = useT()
  const queryClient = useQueryClient()
  const general = useQuery(kit.queries.general.settingsGet()).data
  const siteName = general?.site_name
  const logoFileId = general?.logo_file_id
  // 平台名称或 Logo 保存后刷新公开站点信息缓存，顶栏、登录页与浏览器标签图标立即同步更新。
  useEffect(() => {
    if (siteName !== undefined || logoFileId !== undefined) {
      void queryClient.invalidateQueries({ queryKey: kit.queries.site.get().queryKey })
    }
  }, [siteName, logoFileId, queryClient])
  return (
    <Page
      title={t("nav.general_settings")}
      tabs={[
        {
          value: generalSettings.name,
          label: generalSettings.title,
          content: (
            <SettingsForm
              model={generalSettings}
              title={null}
              description={t("settings.general_description")}
              inputs={{
                logo_file_id: LogoField,
                require_admin_two_factor: RequireAdminTwoFactorField,
                require_member_two_factor: RequireMemberTwoFactorField,
              }}
            />
          ),
        },
        {
          value: mailSettings.name,
          label: mailSettings.title,
          content: (
            <Stack gap="lg">
              <SettingsForm
                model={mailSettings}
                title={null}
                description={t("settings.mail_description")}
                inputs={{ api_key: APIKeyField }}
              />
              <MailTestCard />
            </Stack>
          ),
        },
        {
          value: "attachments",
          label: t("settings.attachments_tab"),
          content: <AttachmentsSettingsCard />,
        },
      ]}
    />
  )
}
