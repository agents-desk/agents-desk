import {
  Autocomplete,
  Badge,
  Button,
  Group,
  NumberInput,
  SimpleGrid,
  Stack,
  Text,
  TextInput,
} from "@mantine/core"
import { notifications } from "@mantine/notifications"
import { IconPlayerPlay, IconRefresh } from "@tabler/icons-react"
import { useQuery, useQueryClient } from "@tanstack/react-query"
import { createFileRoute } from "@tanstack/react-router"
import type { ErrorInfo } from "@go-tenon/client"
import {
  applyServerErrors,
  FormError,
  FormSection,
  notifyError,
  notifySuccess,
  Page,
  SecretInput,
  useSchemaForm,
  useT,
} from "@go-tenon/ui"
import type { LlmCallType, LlmGatewayModel, LlmSettings, LlmTestModelResult } from "@agents-desk/client/admin"
import { useEffect, useMemo, useState } from "react"
import { api, kit } from "../../../api"

export const Route = createFileRoute("/_app/settings/model")({
  staticData: { title: "nav.model", icon: "ai", order: 4, permission: "platform-settings:manage" },
  component: ModelSettings,
})

const queryKey = ["llm", "settings"]

const emptySettings: LlmSettings = {
  gateway: { base_url: "", api_key: "" },
  models: {
    chat: "",
    fast_router: "",
    translation: "",
    embedding: "",
    rerank: "",
    transcribe: "",
  },
  default_budget: {
    daily_cost_usd: 0,
    monthly_cost_usd: 0,
    daily_total_tokens: 0,
  },
}

interface ModelSlotSpec {
  callType: LlmCallType
  field: keyof LlmSettings["models"]
  preferredTypes: string[]
  labelKey:
    | "model.chat_label"
    | "model.fast_router_label"
    | "model.translation_label"
    | "model.embedding_label"
    | "model.rerank_label"
    | "model.transcribe_label"
  descKey:
    | "model.chat_description"
    | "model.fast_router_description"
    | "model.translation_description"
    | "model.embedding_description"
    | "model.rerank_description"
    | "model.transcribe_description"
  placeholder: string
}

const modelSlots: ModelSlotSpec[] = [
  {
    callType: "chat",
    field: "chat",
    preferredTypes: ["text", "chat"],
    labelKey: "model.chat_label",
    descKey: "model.chat_description",
    placeholder: "chat-pro",
  },
  {
    callType: "fast_router",
    field: "fast_router",
    preferredTypes: ["text", "chat", "decision"],
    labelKey: "model.fast_router_label",
    descKey: "model.fast_router_description",
    placeholder: "router-fast",
  },
  {
    callType: "translation",
    field: "translation",
    preferredTypes: ["translation"],
    labelKey: "model.translation_label",
    descKey: "model.translation_description",
    placeholder: "auto-translate",
  },
  {
    callType: "embedding",
    field: "embedding",
    preferredTypes: ["embedding"],
    labelKey: "model.embedding_label",
    descKey: "model.embedding_description",
    placeholder: "embed-large",
  },
  {
    callType: "rerank",
    field: "rerank",
    preferredTypes: ["rerank"],
    labelKey: "model.rerank_label",
    descKey: "model.rerank_description",
    placeholder: "rerank-v3",
  },
  {
    callType: "transcribe",
    field: "transcribe",
    preferredTypes: ["transcription"],
    labelKey: "model.transcribe_label",
    descKey: "model.transcribe_description",
    placeholder: "whisper-1",
  },
]

// ModelSettings 是统一模型网关、各业务调用类型逻辑模型名及默认工作区熔断配额的配置表单，
// 支持保存前拉取网关可用模型列表与按调用类型发起实时探针测试。
function ModelSettings() {
  const queryClient = useQueryClient()
  const current = useQuery({ queryKey, queryFn: () => api.llm.settingsGet() })
  const t = useT()
  const form = useSchemaForm({
    schema: kit.schemas.llm.settingsSave.body,
    rules: kit,
    initialValues: emptySettings,
  })
  const [error, setError] = useState<ErrorInfo>()
  const [gatewayModels, setGatewayModels] = useState<LlmGatewayModel[]>([])
  const [fetchingModels, setFetchingModels] = useState(false)
  const [testing, setTesting] = useState<Partial<Record<LlmCallType, boolean>>>({})
  const [testingAll, setTestingAll] = useState(false)

  const load = (s: LlmSettings) => {
    form.setInitialValues(s)
    form.reset()
  }

  useEffect(() => {
    if (current.data) load(current.data)
  }, [current.data])

  const modelById = useMemo(() => new Map(gatewayModels.map((m) => [m.id, m])), [gatewayModels])
  const optionsForSlot = (preferredTypes: string[]) => {
    const matched: string[] = []
    const others: string[] = []
    for (const m of gatewayModels) {
      if (m.type && preferredTypes.includes(m.type)) {
        matched.push(m.id)
      } else {
        others.push(m.id)
      }
    }
    return [...matched, ...others]
  }

  const baseURL = form.values.gateway.base_url.trim()
  const configuredSlots = modelSlots.filter((s) => form.values.models[s.field].trim() !== "")
  const anyTesting = testingAll || Object.values(testing).some(Boolean)

  // 从当前填写的统一模型网关拉取可用模型列表，并通过 Toast 反馈结果。
  const handleFetchModels = async () => {
    if (!baseURL) return
    setFetchingModels(true)
    try {
      const res = await api.llm.gatewayModels({
        base_url: baseURL,
        api_key: form.values.gateway.api_key.trim(),
      })
      if (res.ok) {
        setGatewayModels(res.models)
        if (res.models.length > 0) {
          notifySuccess(t("model.fetch_models_ok", { count: res.models.length, ms: res.duration_ms }))
        } else {
          notifications.show({
            message: t("model.fetch_models_empty", { ms: res.duration_ms }),
            color: "yellow",
            autoClose: 4000,
          })
        }
        return
      }
      setGatewayModels([])
      const details = [res.error, res.request_id ? t("model.test_request_id", { id: res.request_id }) : ""]
        .filter(Boolean)
        .join(" · ")
      notifications.show({
        title: t("model.fetch_models_failed", { ms: res.duration_ms }),
        message: details || t("model.fetch_models_failed", { ms: res.duration_ms }),
        color: "red",
        autoClose: 8000,
      })
    } catch (err) {
      notifyError(err)
    } finally {
      setFetchingModels(false)
    }
  }

  // 对指定调用类型发起最小探针请求；单次点击时通过 Toast 弹出结果，批量测试时静默返回由外层汇总弹窗。
  const runModelTest = async (slot: ModelSlotSpec, notify: boolean): Promise<LlmTestModelResult | undefined> => {
    const modelName = form.values.models[slot.field].trim()
    if (!baseURL || !modelName) return undefined
    setTesting((prev) => ({ ...prev, [slot.callType]: true }))
    try {
      const res = await api.llm.modelTest({
        gateway: {
          base_url: baseURL,
          api_key: form.values.gateway.api_key.trim(),
        },
        call_type: slot.callType,
        model: modelName,
      })
      if (notify) {
        const label = t(slot.labelKey)
        if (res.ok) {
          notifySuccess(t("model.test_single_passed", { label, ms: res.duration_ms }))
        } else {
          const details = [res.error, res.request_id ? t("model.test_request_id", { id: res.request_id }) : ""]
            .filter(Boolean)
            .join(" · ")
          notifications.show({
            title: t("model.test_single_failed", { label, ms: res.duration_ms }),
            message: details || t("model.test_failed"),
            color: "red",
            autoClose: 8000,
          })
        }
      }
      return res
    } catch (err) {
      if (notify) notifyError(err)
      return undefined
    } finally {
      setTesting((prev) => ({ ...prev, [slot.callType]: false }))
    }
  }

  // 并发测试全部已填模型，并在全部完成后弹出一条汇总 Toast。
  const handleTestAll = async () => {
    if (!baseURL || configuredSlots.length === 0) return
    setTestingAll(true)
    try {
      const settled = await Promise.all(
        configuredSlots.map(async (slot) => ({ slot, res: await runModelTest(slot, false) })),
      )
      const passed = settled.filter((item) => item.res?.ok).length
      const failedItems = settled.filter((item) => item.res && !item.res.ok)
      if (failedItems.length === 0 && passed === settled.length) {
        notifySuccess(t("model.test_all_passed", { total: passed }))
        return
      }
      const failedSummary = failedItems
        .map((item) => `${t(item.slot.labelKey)}: ${item.res?.error || t("model.test_failed")}`)
        .join("\n")
      notifications.show({
        title: t("model.test_all_partial_failed", { passed, failed: settled.length - passed }),
        message: failedSummary || t("model.test_failed"),
        color: "red",
        autoClose: 8000,
      })
    } finally {
      setTestingAll(false)
    }
  }

  const baseURLProps = form.getInputProps("gateway.base_url")
  const apiKeyProps = form.getInputProps("gateway.api_key")

  return (
    <Page title={t("nav.model")} description={t("model.description")}>
      <form
        noValidate
        onSubmit={form.onSubmit(async (values) => {
          setError(undefined)
          try {
            const saved = await api.llm.settingsSave(values)
            queryClient.setQueryData<LlmSettings>(queryKey, saved)
            load(saved)
            notifySuccess(t("common.saved"))
          } catch (err) {
            setError(applyServerErrors(form, err))
          }
        })}
      >
        <Stack gap="md">
          <FormError error={error} form={form} />
          <FormSection
            title={t("model.gateway_title")}
            description={t("model.gateway_description")}
            actions={
              <Group gap="xs">
                {gatewayModels.length > 0 && (
                  <Badge color="green" variant="light" size="sm">
                    {t("model.fetch_models_badge", { count: gatewayModels.length })}
                  </Badge>
                )}
                <Button
                  type="button"
                  variant="default"
                  size="xs"
                  leftSection={<IconRefresh size={14} />}
                  disabled={!baseURL || fetchingModels}
                  loading={fetchingModels}
                  onClick={() => void handleFetchModels()}
                >
                  {t("model.fetch_models")}
                </Button>
              </Group>
            }
          >
            <TextInput
              label={t("model.base_url")}
              placeholder="https://gateway.example.com/v1"
              {...baseURLProps}
              onChange={(event) => {
                baseURLProps.onChange(event)
                setGatewayModels([])
              }}
            />
            <SecretInput
              label={t("model.api_key")}
              {...apiKeyProps}
              onChange={(event) => {
                apiKeyProps.onChange(event)
                setGatewayModels([])
              }}
            />
          </FormSection>

          <FormSection
            title={t("model.models_title")}
            description={t("model.models_description")}
            actions={
              <Button
                type="button"
                variant="default"
                size="xs"
                leftSection={<IconPlayerPlay size={14} />}
                disabled={!baseURL || configuredSlots.length === 0 || anyTesting}
                loading={testingAll}
                onClick={() => void handleTestAll()}
              >
                {t("model.test_all")}
              </Button>
            }
          >
            <Stack gap="md">
              {modelSlots.map((slot) => {
                const value = form.values.models[slot.field]
                const fieldError = form.errors[`models.${slot.field}`]
                const slotTesting = Boolean(testing[slot.callType])
                return (
                  <Stack key={slot.callType} gap={4}>
                    <div>
                      <Text size="sm" fw={500}>
                        {t(slot.labelKey)}
                      </Text>
                      <Text size="xs" c="dimmed">
                        {t(slot.descKey)}
                      </Text>
                    </div>
                    <Group align="flex-start" gap="xs" wrap="nowrap">
                      <Autocomplete
                        aria-label={t(slot.labelKey)}
                        placeholder={slot.placeholder}
                        data={optionsForSlot(slot.preferredTypes)}
                        maxDropdownHeight={240}
                        value={value}
                        error={fieldError}
                        onChange={(nextValue) => form.setFieldValue(`models.${slot.field}`, nextValue)}
                        renderOption={({ option }) => {
                          const meta = modelById.get(option.value)
                          const metaText = [meta?.type, meta?.owned_by].filter(Boolean).join(" · ")
                          return (
                            <Group justify="space-between" gap="xs" wrap="nowrap" style={{ width: "100%" }}>
                              <Text size="sm" truncate="end">
                                {option.value}
                              </Text>
                              {metaText && (
                                <Text size="xs" c="dimmed" style={{ flexShrink: 0 }}>
                                  {metaText}
                                </Text>
                              )}
                            </Group>
                          )
                        }}
                        style={{ flex: 1 }}
                      />
                      <Button
                        type="button"
                        variant="default"
                        disabled={!baseURL || value.trim() === "" || slotTesting}
                        loading={slotTesting}
                        onClick={() => void runModelTest(slot, true)}
                      >
                        {t("model.test_action")}
                      </Button>
                    </Group>
                  </Stack>
                )
              })}
            </Stack>
          </FormSection>

          <FormSection title={t("model.budget_title")} description={t("model.budget_description")}>
            <SimpleGrid cols={{ base: 1, sm: 3 }}>
              <NumberInput
                label={t("model.budget_daily_cost")}
                min={0}
                max={100000}
                decimalScale={4}
                allowNegative={false}
                value={form.values.default_budget.daily_cost_usd}
                onChange={(v) => form.setFieldValue("default_budget.daily_cost_usd", typeof v === "number" ? v : 0)}
                error={form.errors["default_budget.daily_cost_usd"]}
              />
              <NumberInput
                label={t("model.budget_monthly_cost")}
                min={0}
                max={1000000}
                decimalScale={4}
                allowNegative={false}
                value={form.values.default_budget.monthly_cost_usd}
                onChange={(v) => form.setFieldValue("default_budget.monthly_cost_usd", typeof v === "number" ? v : 0)}
                error={form.errors["default_budget.monthly_cost_usd"]}
              />
              <NumberInput
                label={t("model.budget_daily_tokens")}
                min={0}
                max={10000000000}
                allowDecimal={false}
                allowNegative={false}
                value={form.values.default_budget.daily_total_tokens}
                onChange={(v) => form.setFieldValue("default_budget.daily_total_tokens", typeof v === "number" ? v : 0)}
                error={form.errors["default_budget.daily_total_tokens"]}
              />
            </SimpleGrid>
          </FormSection>
          <Group justify="flex-end">
            <Button type="submit" disabled={!form.isDirty()} loading={form.submitting}>
              {t("common.save")}
            </Button>
          </Group>
        </Stack>
      </form>
    </Page>
  )
}
