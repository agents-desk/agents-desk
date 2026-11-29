import type {
  ChannelBusinessPolicy,
  TgaccountAccountDTO,
  TgaccountSyncConfig,
} from "@agents-desk/client/tenant"
import { fieldErrors } from "@go-tenon/client"
import {
  Alert,
  Badge,
  Button,
  Divider,
  Group,
  MultiSelect,
  SegmentedControl,
  Select,
  SimpleGrid,
  Skeleton,
  Stack,
  Switch,
  Text,
  TextInput,
} from "@mantine/core"
import { useForm } from "@mantine/form"
import { IconKey, IconRefresh } from "@tabler/icons-react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { useNavigate, useSearch } from "@tanstack/react-router"
import {
  applyServerErrors,
  FormError,
  FormSection,
  notifyError,
  notifySuccess,
  Page,
  StatusDot,
  useLanguage,
  useT,
  useTimeZone,
} from "@go-tenon/ui"
import { type ReactNode, useEffect, useMemo, useState } from "react"
import { kit, tenantApi } from "../../api"
import { useUnsavedGuard } from "../../components/unsaved-guard"
import { useMe, useMembers } from "../../inbox/data"
import { fullDateTime } from "../../inbox/format"
import { TelegramLoginModal } from "./telegram-modals"

interface TelegramAccountFormValues {
  name: string
  enabled: boolean
  sync: {
    sync_outgoing: boolean
    sync_media: boolean
    group_mode: "all" | "mentions_only"
  }
  business: {
    default_collaborator_ids: string[]
    default_tag_ids: string[]
    translation_tone: "" | "friendly" | "neutral" | "formal"
  }
}

function toFormValues(acc: TgaccountAccountDTO): TelegramAccountFormValues {
  return {
    name: acc.name,
    enabled: acc.enabled,
    sync: {
      sync_outgoing: acc.sync.sync_outgoing,
      sync_media: acc.sync.sync_media,
      group_mode: acc.sync.group_mode === "mentions_only" ? "mentions_only" : "all",
    },
    business: {
      default_collaborator_ids: acc.business.default_collaborator_ids ?? [],
      default_tag_ids: acc.business.default_tag_ids ?? [],
      translation_tone: (acc.business.translation_tone ?? "") as "" | "friendly" | "neutral" | "formal",
    },
  }
}

/**
 * TelegramAccountStudio 是成员单个 Telegram 个人号商务渠道的配置工作台：
 * 包含「基本设置与同步」（连接健康诊断、手动重连、原地重新授权、消息与媒体同步偏好）与「通用商务策略」（默认协作成员、自动标签、翻译语气）。
 */
export function TelegramAccountStudio({ slug, id }: { slug: string; id: string }): ReactNode {
  const t = useT()
  const ui = useLanguage()
  const zone = useTimeZone()
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const tab = (useSearch({ strict: false }) as { tab?: string }).tab || "config"

  const accountQuery = useQuery(kit.queries.tgaccount.get(id))
  const listQuery = useQuery(kit.queries.tgaccount.list())
  const me = useMe()
  const members = useMembers().list
  const tagsQuery = useQuery(kit.queries.tag.list({ per_page: 100 }))

  const account = accountQuery.data
  const platformConfigured = listQuery.data?.configured ?? true

  const [serverError, setServerError] = useState<ReturnType<typeof applyServerErrors>>()
  const [reauthOpen, setReauthOpen] = useState(false)

  const form = useForm<TelegramAccountFormValues>({
    initialValues: {
      name: "",
      enabled: true,
      sync: {
        sync_outgoing: true,
        sync_media: true,
        group_mode: "all",
      },
      business: {
        default_collaborator_ids: [],
        default_tag_ids: [],
        translation_tone: "",
      },
    },
  })

  const [syncedKey, setSyncedKey] = useState("")
  useEffect(() => {
    if (!account) return
    const key = `${account.id}:${account.updated_at}`
    if (key === syncedKey) return
    const next = toFormValues(account)
    form.setValues(next)
    form.resetDirty(next)
    setSyncedKey(key)
  }, [account, form, syncedKey])

  const dirty = form.isDirty()
  useUnsavedGuard(dirty)

  const invalidate = () => {
    void queryClient.invalidateQueries({ queryKey: kit.queries.tgaccount.key() })
    void queryClient.invalidateQueries({ queryKey: kit.queries.chat.key() })
  }

  const save = useMutation({
    mutationFn: (v: TelegramAccountFormValues) => {
      const sync: TgaccountSyncConfig = {
        sync_outgoing: v.sync.sync_outgoing,
        sync_media: v.sync.sync_media,
        group_mode: v.sync.group_mode,
      }
      const business: ChannelBusinessPolicy = {
        default_collaborator_ids: v.business.default_collaborator_ids,
        default_tag_ids: v.business.default_tag_ids,
        translation_tone: v.business.translation_tone || undefined,
      }
      return tenantApi.tgaccount.update(id, {
        name: v.name.trim(),
        enabled: v.enabled,
        sync,
        business,
      })
    },
    onSuccess: (updated) => {
      setServerError(undefined)
      queryClient.setQueryData(kit.queries.tgaccount.get(id).queryKey, updated)
      const next = toFormValues(updated)
      form.setValues(next)
      form.resetDirty(next)
      setSyncedKey(`${updated.id}:${updated.updated_at}`)
      invalidate()
      notifySuccess(t("common.saved"))
    },
    onError: (err) => {
      setServerError(applyServerErrors(form, err))
      const fields = Object.keys(fieldErrors(err))
      if (fields.length === 0) return
      const onlyPolicy = fields.every((f) => f.startsWith("business."))
      const hasConfig = fields.some((f) => !f.startsWith("business."))
      if (onlyPolicy && tab !== "policy") {
        void navigate({ to: ".", search: ((prev: Record<string, unknown>) => ({ ...prev, tab: "policy" })) as never, replace: true })
      } else if (hasConfig && tab === "policy") {
        void navigate({ to: ".", search: ((prev: Record<string, unknown>) => ({ ...prev, tab: undefined })) as never, replace: true })
      }
    },
  })

  const reconnect = useMutation({
    mutationFn: () => tenantApi.tgaccount.reconnect(id),
    onSuccess: (updated) => {
      queryClient.setQueryData(kit.queries.tgaccount.get(id).queryKey, updated)
      invalidate()
      notifySuccess(t("tg_studio.reconnected"))
    },
    onError: (err) => notifyError(err),
  })

  const handleDiscard = () => {
    if (!account) return
    const next = toFormValues(account)
    form.setValues(next)
    form.resetDirty(next)
    setServerError(undefined)
  }

  const memberOptions = useMemo(
    () => members.filter((m) => m.id !== me.data?.id).map((m) => ({ value: m.id, label: m.name })),
    [me.data?.id, members],
  )
  const tagOptions = useMemo(
    () => (tagsQuery.data?.items ?? []).map((tg) => ({ value: tg.id, label: tg.name })),
    [tagsQuery.data?.items],
  )

  const statusBadge = useMemo(() => {
    if (!account) return null
    const [color, label] = !account.enabled
      ? (["gray", t("common.disabled")] as const)
      : account.status === "connected"
        ? (["green", t("business_channels.tg_status_connected")] as const)
        : account.status === "auth_expired"
          ? (["red", t("business_channels.tg_status_expired")] as const)
          : (["gray", t("business_channels.tg_status_disconnected")] as const)
    return <StatusDot color={color}>{label}</StatusDot>
  }, [account, t])

  const identityMeta = account
    ? [account.display_name, account.username ? `@${account.username}` : "", account.phone].filter(Boolean).join(" · ")
    : ""

  return (
    <>
      <Page
        title={account ? account.name : t("tg_studio.title")}
        back={() => void navigate({ to: "/$slug/settings/business-channels", params: { slug }, search: { tab: "telegram" } })}
        actions={
          account ? (
            <Group gap="xs">
              {dirty && (
                <Badge variant="light" color="yellow">
                  {t("common.unsaved")}
                </Badge>
              )}
              <Button variant="default" size="sm" disabled={!dirty || save.isPending} onClick={handleDiscard}>
                {t("common.discard")}
              </Button>
              <Button size="sm" disabled={!dirty} loading={save.isPending} onClick={() => void form.onSubmit((v) => save.mutate(v))()}>
                {t("common.save")}
              </Button>
            </Group>
          ) : undefined
        }
        tabs={[
          {
            value: "config",
            label: t("tg_studio.tab_config"),
            content: accountQuery.isPending ? (
              <Stack gap="md">
                <Skeleton height={130} radius="md" />
                <Skeleton height={220} radius="md" />
                <Skeleton height={200} radius="md" />
              </Stack>
            ) : account ? (
              <form noValidate onSubmit={form.onSubmit((v) => save.mutate(v))}>
                <Stack gap="md">
                  <FormSection
                    title={t("tg_studio.health_title")}
                    description={t("tg_studio.health_desc")}
                    actions={
                      <Group gap="xs">
                        <Button
                          size="xs"
                          variant="default"
                          leftSection={<IconRefresh size={14} />}
                          loading={reconnect.isPending}
                          disabled={account.status === "auth_expired"}
                          onClick={() => reconnect.mutate()}
                        >
                          {t("tg_studio.reconnect")}
                        </Button>
                        {platformConfigured && (
                          <Button
                            size="xs"
                            variant={account.status === "auth_expired" ? "filled" : "light"}
                            color={account.status === "auth_expired" ? "deep-orange" : "bright-blue"}
                            leftSection={<IconKey size={14} />}
                            onClick={() => setReauthOpen(true)}
                          >
                            {t("tg_studio.reauth")}
                          </Button>
                        )}
                      </Group>
                    }
                  >
                    <Group justify="space-between" align="center" wrap="wrap" gap="sm">
                      <Stack gap={2}>
                        <Group gap="sm">
                          {statusBadge}
                          {identityMeta && (
                            <Text size="xs" c="dimmed">
                              {identityMeta}
                            </Text>
                          )}
                          <Badge size="xs" variant="light" color="gray">
                            {t("tg_studio.synced_chats_count", { n: account.chat_count })}
                          </Badge>
                        </Group>
                        <Text size="xs" c="dimmed">
                          {account.last_synced_at
                            ? t("tg_studio.last_synced", { time: fullDateTime(account.last_synced_at, ui, zone) })
                            : t("tg_studio.never_synced")}
                        </Text>
                      </Stack>
                    </Group>
                    {account.last_error && (
                      <Alert color="red" variant="light">
                        <Text size="xs">{account.last_error}</Text>
                      </Alert>
                    )}
                  </FormSection>

                  <FormSection title={t("tg_studio.section_basic")} description={t("tg_studio.section_basic_desc")}>
                    <TextInput
                      label={t("business_channels.tg_account_name")}
                      placeholder={t("business_channels.tg_account_name_placeholder")}
                      required
                      maxLength={60}
                      {...form.getInputProps("name")}
                    />
                    <Switch
                      label={t("tg_studio.enabled")}
                      description={t("tg_studio.enabled_hint")}
                      {...form.getInputProps("enabled", { type: "checkbox" })}
                    />
                  </FormSection>

                  <FormSection title={t("tg_studio.section_sync")} description={t("tg_studio.section_sync_desc")}>
                    <SimpleGrid cols={{ base: 1, sm: 2 }} spacing="md">
                      <Switch
                        label={t("tg_studio.sync_outgoing")}
                        description={t("tg_studio.sync_outgoing_hint")}
                        {...form.getInputProps("sync.sync_outgoing", { type: "checkbox" })}
                      />
                      <Switch
                        label={t("tg_studio.sync_media")}
                        description={t("tg_studio.sync_media_hint")}
                        {...form.getInputProps("sync.sync_media", { type: "checkbox" })}
                      />
                    </SimpleGrid>

                    <Stack gap={4}>
                      <Text size="sm" fw={500}>
                        {t("tg_studio.group_mode")}
                      </Text>
                      <SegmentedControl
                        value={form.values.sync.group_mode}
                        onChange={(v) => form.setFieldValue("sync.group_mode", v === "mentions_only" ? "mentions_only" : "all")}
                        data={[
                          { value: "all", label: t("tg_studio.group_all") },
                          { value: "mentions_only", label: t("tg_studio.group_mentions") },
                        ]}
                      />
                    </Stack>
                  </FormSection>
                </Stack>
              </form>
            ) : null,
          },
          {
            value: "policy",
            label: t("biz_studio.section_policy"),
            content: accountQuery.isPending ? (
              <Skeleton height={240} radius="md" />
            ) : account ? (
              <form noValidate onSubmit={form.onSubmit((v) => save.mutate(v))}>
                <FormSection title={t("biz_studio.section_policy")} description={t("biz_studio.section_policy_desc")}>
                  <SimpleGrid cols={{ base: 1, sm: 2 }} spacing="sm">
                    <MultiSelect
                      label={t("biz_studio.collaborators")}
                      description={t("biz_studio.collaborators_hint")}
                      inputWrapperOrder={["label", "input", "description", "error"]}
                      placeholder={t("biz_studio.collaborators_placeholder")}
                      data={memberOptions}
                      searchable
                      clearable
                      {...form.getInputProps("business.default_collaborator_ids")}
                    />
                    <MultiSelect
                      label={t("biz_studio.default_tags")}
                      description={t("biz_studio.default_tags_hint")}
                      inputWrapperOrder={["label", "input", "description", "error"]}
                      placeholder={t("biz_studio.default_tags_placeholder")}
                      data={tagOptions}
                      searchable
                      clearable
                      {...form.getInputProps("business.default_tag_ids")}
                    />
                  </SimpleGrid>
                  <Divider />
                  <Select
                    label={t("biz_studio.translation_tone")}
                    data={[
                      { value: "", label: t("biz_studio.tone_inherit") },
                      { value: "formal", label: kit.label("TranslationTone", "formal") },
                      { value: "neutral", label: kit.label("TranslationTone", "neutral") },
                      { value: "friendly", label: kit.label("TranslationTone", "friendly") },
                    ]}
                    value={form.values.business.translation_tone}
                    error={form.errors["business.translation_tone"]}
                    onChange={(v) =>
                      form.setFieldValue("business.translation_tone", (v ?? "") as "" | "friendly" | "neutral" | "formal")
                    }
                  />
                </FormSection>
              </form>
            ) : null,
          },
        ]}
      >
        <FormError error={serverError} />
      </Page>

      <TelegramLoginModal
        opened={reauthOpen}
        reconnectAccount={account ?? null}
        onClose={() => setReauthOpen(false)}
        onConnected={(updated) => {
          queryClient.setQueryData(kit.queries.tgaccount.get(id).queryKey, updated)
          invalidate()
          setReauthOpen(false)
        }}
      />
    </>
  )
}
