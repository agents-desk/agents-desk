// 谷歌验证器两步认证通用组件：提供扫码绑定区块、一次性恢复码展示面板以及账号安全设置面板（开启、换绑、重置恢复码、关闭）。

import type { ErrorInfo } from "@go-tenon/client"
import {
  ActionIcon,
  Alert,
  Badge,
  Box,
  Button,
  Code,
  CopyButton,
  Group,
  Modal,
  Paper,
  PasswordInput,
  PinInput,
  SimpleGrid,
  Stack,
  Text,
  Tooltip,
} from "@mantine/core"
import {
  IconAlertTriangle,
  IconCheck,
  IconCopy,
  IconDownload,
  IconKey,
  IconRefresh,
  IconShieldCheck,
  IconShieldOff,
} from "@tabler/icons-react"
import { type FormEvent, type ReactNode, useState } from "react"
import { notifyError, notifySuccess } from "../components/feedback"
import { FormError } from "../components/form/form"
import { serverErrors } from "../components/form/rules"
import { useText } from "../i18n/i18n"

/** 开始绑定或强制绑定 TOTP 时服务端返回的二维码与手动密钥。 */
export interface TwoFactorSetupData {
  secret: string
  uri?: string
  qr_data_url: string
}

/** 开始更换验证器设备时服务端返回的换绑凭证与新二维码。 */
export interface TwoFactorRotateData extends TwoFactorSetupData {
  token: string
}

/** 确认绑定、换绑或重新生成恢复码返回的一次性恢复码列表。 */
export interface TwoFactorCodesData {
  recovery_codes: string[]
}

/** 当前账号的两步认证状态。 */
export interface TwoFactorStatusData {
  enabled: boolean
  required: boolean
  recovery_codes_left: number
}

/** 登录接口可能返回的两步认证或强制绑定挑战结果。 */
export interface TwoFactorLoginResult {
  status?: "authenticated" | "two_factor_required" | "enroll_required"
  pending?: string
  enroll?: string
  totp?: TwoFactorSetupData
}

/** 将单条文本错误信息包装为 FormError 接受的 ErrorInfo。 */
export function toErrorInfo(message: string, requestId?: string): ErrorInfo {
  return { kind: "invalid", message, fields: [], params: {}, requestId }
}

/** 判断登录返回值是否为需要继续处理的二次验证或强制绑定挑战。 */
export function asTwoFactorChallenge(value: unknown): TwoFactorLoginResult | null {
  if (!value || typeof value !== "object") return null
  const r = value as TwoFactorLoginResult
  if (r.status === "two_factor_required" && r.pending) return r
  if (r.status === "enroll_required" && r.enroll && r.totp) return r
  if (!r.status && r.pending) return { ...r, status: "two_factor_required" }
  if (!r.status && r.enroll && r.totp) return { ...r, status: "enroll_required" }
  return null
}

/** TotpQrStep 的选项。 */
export interface TotpQrStepProps {
  /** 服务端返回的二维码 DataURL 与手动密钥。 */
  setup: TwoFactorSetupData
  /** 提交 6 位动态验证码。 */
  onSubmit: (code: string) => Promise<void>
  /** 提交按钮文案。 */
  submitLabel: string
  /** 提交按钮尺寸。 */
  submitSize?: "xs" | "sm" | "md" | "lg"
  /** 是否处于提交中状态。 */
  loading?: boolean
  /** 表单顶部错误提示。 */
  error?: ErrorInfo
  /** 输入变化时清除错误的回调。 */
  onCodeChange?: () => void
  /** 底部左侧的次要操作（如“取消”或“返回重新登录”）。 */
  secondaryAction?: ReactNode
}

/** 展示二维码、手动密钥复制与 6 位动态验证码输入的通用绑定步骤。 */
export function TotpQrStep({
  setup,
  onSubmit,
  submitLabel,
  submitSize,
  loading = false,
  error,
  onCodeChange,
  secondaryAction,
}: TotpQrStepProps): ReactNode {
  const t = useText()
  const [code, setCode] = useState("")
  const [localError, setLocalError] = useState<ErrorInfo>()

  const submit = async (e: FormEvent) => {
    e.preventDefault()
    const trimmed = code.trim()
    if (trimmed.length !== 6) {
      setLocalError(toErrorInfo(t("tenon.two_factor.code_required")))
      return
    }
    setLocalError(undefined)
    await onSubmit(trimmed)
  }

  return (
    <form onSubmit={submit} noValidate>
      <Stack gap="md">
        <FormError error={error ?? localError} />
        <Text size="sm" c="dimmed">
          {t("tenon.two_factor.scan_hint")}
        </Text>
        <Box
          mx="auto"
          p="sm"
          style={{
            background: "var(--mantine-color-white)",
            borderRadius: "var(--mantine-radius-md)",
            border: "1px solid var(--tn-border)",
          }}
        >
          <img
            src={setup.qr_data_url}
            alt={t("tenon.two_factor.title")}
            width={184}
            height={184}
            style={{ display: "block", imageRendering: "pixelated" }}
          />
        </Box>
        <Stack gap={4}>
          <Text size="xs" c="dimmed">
            {t("tenon.two_factor.manual_secret")}
          </Text>
          <Group gap="xs" wrap="nowrap">
            <Code style={{ flex: 1, fontSize: "var(--mantine-font-size-xs)", wordBreak: "break-all" }}>
              {setup.secret}
            </Code>
            <CopyButton value={setup.secret} timeout={1500}>
              {({ copied, copy }) => (
                <Tooltip label={copied ? t("tenon.two_factor.copied") : t("tenon.two_factor.copy_secret")}>
                  <ActionIcon
                    variant="subtle"
                    color={copied ? "green" : "gray"}
                    onClick={copy}
                    aria-label={t("tenon.two_factor.copy_secret")}
                  >
                    {copied ? <IconCheck size={16} /> : <IconCopy size={16} />}
                  </ActionIcon>
                </Tooltip>
              )}
            </CopyButton>
          </Group>
        </Stack>
        <Stack gap={6} align="center">
          <Text size="sm" fw={500}>
            {t("tenon.two_factor.code_label")}
          </Text>
          <PinInput
            length={6}
            type="number"
            oneTimeCode
            autoFocus
            value={code}
            onChange={(value) => {
              setCode(value)
              if (localError) setLocalError(undefined)
              onCodeChange?.()
            }}
          />
        </Stack>
        {secondaryAction ? (
          <Group justify="space-between" mt="xs">
            {secondaryAction}
            <Button type="submit" loading={loading} size={submitSize}>
              {submitLabel}
            </Button>
          </Group>
        ) : (
          <Button type="submit" loading={loading} fullWidth size={submitSize} mt="xs">
            {submitLabel}
          </Button>
        )}
      </Stack>
    </form>
  )
}

/** RecoveryCodesPanel 的选项。 */
export interface RecoveryCodesPanelProps {
  /** 8 个一次性明文恢复码。 */
  codes: string[]
  /** 完成确认回调。 */
  onDone: () => void | Promise<void>
  /** 确认按钮文案，默认 tenon.two_factor.done。 */
  doneLabel?: string
  /** 下载文件名，默认 recovery-codes.txt。 */
  filename?: string
  /** 按钮是否加载中。 */
  loading?: boolean
}

/** 一次性展示 8 个恢复码，并提供一键复制与下载为文本文件。 */
export function RecoveryCodesPanel({
  codes,
  onDone,
  doneLabel,
  filename = "recovery-codes.txt",
  loading = false,
}: RecoveryCodesPanelProps): ReactNode {
  const t = useText()
  const joined = codes.join("\n")

  const download = () => {
    const blob = new Blob([`${joined}\n`], { type: "text/plain;charset=utf-8" })
    const url = URL.createObjectURL(blob)
    const link = document.createElement("a")
    link.href = url
    link.download = filename
    document.body.appendChild(link)
    link.click()
    link.remove()
    URL.revokeObjectURL(url)
  }

  return (
    <Stack gap="md">
      <Alert color="deep-orange" variant="light" icon={<IconAlertTriangle size={16} />}>
        {t("tenon.two_factor.recovery_codes_once")}
      </Alert>
      <Text size="sm" c="dimmed">
        {t("tenon.two_factor.recovery_codes_hint")}
      </Text>
      <SimpleGrid cols={2} spacing="xs">
        {codes.map((c) => (
          <Code key={c} ta="center" py={6} style={{ fontSize: "var(--mantine-font-size-sm)" }}>
            {c}
          </Code>
        ))}
      </SimpleGrid>
      <Group gap="xs" grow>
        <CopyButton value={joined} timeout={1500}>
          {({ copied, copy }) => (
            <Button
              variant="default"
              leftSection={copied ? <IconCheck size={15} /> : <IconCopy size={15} />}
              onClick={copy}
            >
              {copied ? t("tenon.two_factor.copied") : t("tenon.two_factor.copy_all")}
            </Button>
          )}
        </CopyButton>
        <Button variant="default" leftSection={<IconDownload size={15} />} onClick={download}>
          {t("tenon.two_factor.download_codes")}
        </Button>
      </Group>
      <Button fullWidth loading={loading} onClick={() => void onDone()}>
        {doneLabel ?? t("tenon.two_factor.done")}
      </Button>
    </Stack>
  )
}

/** TwoFactorSettings 的选项。 */
export interface TwoFactorSettingsProps {
  /** 当前账号的两步认证状态。 */
  status: TwoFactorStatusData
  /** 开始绑定 TOTP，返回二维码与手动密钥。 */
  setup: () => Promise<TwoFactorSetupData>
  /** 提交 6 位动态验证码确认启用，返回恢复码。 */
  confirm: (values: { code: string }) => Promise<TwoFactorCodesData>
  /** 校验当前密码并开始更换验证器设备，返回换绑凭证与新二维码。 */
  rotateStart: (values: { current_password: string }) => Promise<TwoFactorRotateData>
  /** 提交新验证器的 6 位动态验证码完成换绑，返回新恢复码。 */
  rotateConfirm: (values: { token: string; code: string }) => Promise<TwoFactorCodesData>
  /** 校验当前密码并重新生成恢复码。 */
  regenerateCodes: (values: { current_password: string }) => Promise<TwoFactorCodesData>
  /** 非强制模式下关闭两步认证（需校验当前密码）。 */
  disable?: (values: { current_password: string }) => Promise<unknown>
  /** 状态变更后刷新外部状态的回调。 */
  onChange?: () => void | Promise<void>
  /** 只读场景（例如代为登录）下展示的提示，传入时隐藏写操作按钮。 */
  readOnlyNotice?: ReactNode
}

type ModalState =
  | null
  | { kind: "enable"; setup: TwoFactorSetupData }
  | { kind: "enable_codes"; codes: string[] }
  | { kind: "rotate_password" }
  | { kind: "rotate_qr"; rotate: TwoFactorRotateData }
  | { kind: "rotate_codes"; codes: string[] }
  | { kind: "regenerate_password" }
  | { kind: "regenerate_codes"; codes: string[] }
  | { kind: "disable" }

/** 个人设置页中的谷歌验证器两步认证管理卡片，支持开启、换绑、重新生成恢复码与非强制模式关闭。 */
export function TwoFactorSettings({
  status,
  setup,
  confirm,
  rotateStart,
  rotateConfirm,
  regenerateCodes,
  disable,
  onChange,
  readOnlyNotice,
}: TwoFactorSettingsProps): ReactNode {
  const t = useText()
  const [modal, setModal] = useState<ModalState>(null)
  const [busy, setBusy] = useState(false)
  const [password, setPassword] = useState("")
  const [error, setError] = useState<ErrorInfo>()

  const pickError = (err: unknown, field: string): ErrorInfo | undefined => {
    const parsed = serverErrors(err)
    if (parsed.fields[field]) return toErrorInfo(parsed.fields[field], parsed.form?.requestId)
    return parsed.form
  }

  const closeModal = () => {
    setModal(null)
    setPassword("")
    setError(undefined)
    setBusy(false)
  }

  const startEnable = async () => {
    setBusy(true)
    try {
      const data = await setup()
      setError(undefined)
      setModal({ kind: "enable", setup: data })
    } catch (err) {
      notifyError(err)
    } finally {
      setBusy(false)
    }
  }

  const submitEnable = async (code: string) => {
    setBusy(true)
    setError(undefined)
    try {
      const res = await confirm({ code })
      notifySuccess(t("tenon.two_factor.enabled_success"))
      await onChange?.()
      setModal({ kind: "enable_codes", codes: res.recovery_codes })
    } catch (err) {
      setError(pickError(err, "code"))
    } finally {
      setBusy(false)
    }
  }

  const submitPasswordStep = async (e: FormEvent) => {
    e.preventDefault()
    if (!password) {
      setError(toErrorInfo(t("tenon.two_factor.password_required")))
      return
    }
    if (!modal) return
    setBusy(true)
    setError(undefined)
    try {
      if (modal.kind === "rotate_password") {
        const data = await rotateStart({ current_password: password })
        setPassword("")
        setModal({ kind: "rotate_qr", rotate: data })
      } else if (modal.kind === "regenerate_password") {
        const res = await regenerateCodes({ current_password: password })
        setPassword("")
        notifySuccess(t("tenon.two_factor.regenerate_success"))
        await onChange?.()
        setModal({ kind: "regenerate_codes", codes: res.recovery_codes })
      } else if (modal.kind === "disable" && disable) {
        await disable({ current_password: password })
        notifySuccess(t("tenon.two_factor.disabled_success"))
        await onChange?.()
        closeModal()
      }
    } catch (err) {
      setError(pickError(err, "current_password"))
    } finally {
      setBusy(false)
    }
  }

  const submitRotateConfirm = async (code: string) => {
    if (modal?.kind !== "rotate_qr") return
    setBusy(true)
    setError(undefined)
    try {
      const res = await rotateConfirm({ token: modal.rotate.token, code })
      notifySuccess(t("tenon.two_factor.rotate_success"))
      await onChange?.()
      setModal({ kind: "rotate_codes", codes: res.recovery_codes })
    } catch (err) {
      setError(pickError(err, "code"))
    } finally {
      setBusy(false)
    }
  }

  const modalTitle = (() => {
    switch (modal?.kind) {
      case "enable":
        return t("tenon.two_factor.enable_title")
      case "enable_codes":
      case "rotate_codes":
      case "regenerate_codes":
        return t("tenon.two_factor.recovery_codes_title")
      case "rotate_password":
      case "rotate_qr":
        return t("tenon.two_factor.rotate_title")
      case "regenerate_password":
        return t("tenon.two_factor.regenerate_title")
      case "disable":
        return t("tenon.two_factor.disable_title")
      default:
        return ""
    }
  })()

  const isCodesStep =
    modal?.kind === "enable_codes" || modal?.kind === "rotate_codes" || modal?.kind === "regenerate_codes"

  return (
    <Stack gap="md">
      {readOnlyNotice}
      <Paper withBorder p="md" radius="md">
        <Stack gap="md">
          <Group justify="space-between" align="flex-start" wrap="wrap" gap="xs">
            <Stack gap={4}>
              <Group gap="xs">
                <IconShieldCheck size={18} stroke={1.7} />
                <Text fw={600} size="sm">
                  {t("tenon.two_factor.title")}
                </Text>
                <Badge color={status.enabled ? "green" : "gray"} variant="light" size="sm">
                  {status.enabled ? t("tenon.two_factor.enabled") : t("tenon.two_factor.disabled")}
                </Badge>
                {status.required && (
                  <Badge color="deep-orange" variant="light" size="sm">
                    {t("tenon.two_factor.required_badge")}
                  </Badge>
                )}
              </Group>
              <Text size="sm" c="dimmed">
                {t("tenon.two_factor.description")}
              </Text>
            </Stack>
          </Group>

          {status.enabled && (
            <Stack gap="xs">
              {status.recovery_codes_left <= 2 ? (
                <Alert color="deep-orange" variant="light" icon={<IconAlertTriangle size={16} />}>
                  {t("tenon.two_factor.recovery_codes_low", { count: status.recovery_codes_left })}
                </Alert>
              ) : (
                <Text size="sm" c="dimmed">
                  {t("tenon.two_factor.recovery_codes_left", { count: status.recovery_codes_left })}
                </Text>
              )}
              {status.required && (
                <Text size="xs" c="dimmed">
                  {t("tenon.two_factor.required_no_disable")}
                </Text>
              )}
            </Stack>
          )}

          {!readOnlyNotice && (
            <Group gap="xs" wrap="wrap">
              {!status.enabled ? (
                <Button
                  loading={busy && modal === null}
                  leftSection={<IconShieldCheck size={16} />}
                  onClick={() => void startEnable()}
                >
                  {t("tenon.two_factor.enable")}
                </Button>
              ) : (
                <>
                  <Button
                    variant="default"
                    leftSection={<IconRefresh size={16} />}
                    onClick={() => {
                      setError(undefined)
                      setPassword("")
                      setModal({ kind: "rotate_password" })
                    }}
                  >
                    {t("tenon.two_factor.rotate")}
                  </Button>
                  <Button
                    variant="default"
                    leftSection={<IconKey size={16} />}
                    onClick={() => {
                      setError(undefined)
                      setPassword("")
                      setModal({ kind: "regenerate_password" })
                    }}
                  >
                    {t("tenon.two_factor.regenerate")}
                  </Button>
                  {!status.required && disable && (
                    <Button
                      variant="light"
                      color="red"
                      leftSection={<IconShieldOff size={16} />}
                      onClick={() => {
                        setError(undefined)
                        setPassword("")
                        setModal({ kind: "disable" })
                      }}
                    >
                      {t("tenon.two_factor.disable")}
                    </Button>
                  )}
                </>
              )}
            </Group>
          )}
        </Stack>
      </Paper>

      <Modal
        opened={modal !== null}
        onClose={closeModal}
        title={modalTitle}
        closeOnClickOutside={!isCodesStep}
        closeOnEscape={!isCodesStep}
        withCloseButton={!isCodesStep}
      >
        {modal?.kind === "enable" && (
          <TotpQrStep
            setup={modal.setup}
            onSubmit={submitEnable}
            submitLabel={t("tenon.two_factor.confirm_enable")}
            loading={busy}
            error={error}
            onCodeChange={() => setError(undefined)}
            secondaryAction={
              <Button variant="subtle" color="gray" onClick={closeModal} disabled={busy}>
                {t("tenon.two_factor.cancel")}
              </Button>
            }
          />
        )}

        {modal?.kind === "rotate_qr" && (
          <TotpQrStep
            setup={modal.rotate}
            onSubmit={submitRotateConfirm}
            submitLabel={t("tenon.two_factor.confirm_rotate")}
            loading={busy}
            error={error}
            onCodeChange={() => setError(undefined)}
            secondaryAction={
              <Button variant="subtle" color="gray" onClick={closeModal} disabled={busy}>
                {t("tenon.two_factor.cancel")}
              </Button>
            }
          />
        )}

        {(modal?.kind === "enable_codes" || modal?.kind === "rotate_codes" || modal?.kind === "regenerate_codes") && (
          <RecoveryCodesPanel codes={modal.codes} onDone={closeModal} />
        )}

        {(modal?.kind === "rotate_password" || modal?.kind === "regenerate_password" || modal?.kind === "disable") && (
          <form onSubmit={submitPasswordStep} noValidate>
            <Stack gap="md">
              <FormError error={error} />
              <Text size="sm" c="dimmed">
                {modal.kind === "rotate_password"
                  ? t("tenon.two_factor.rotate_password_description")
                  : modal.kind === "regenerate_password"
                    ? t("tenon.two_factor.regenerate_description")
                    : t("tenon.two_factor.disable_description")}
              </Text>
              <PasswordInput
                label={t("tenon.password.current")}
                required
                autoFocus
                autoComplete="current-password"
                value={password}
                onChange={(e) => {
                  setPassword(e.currentTarget.value)
                  if (error) setError(undefined)
                }}
              />
              <Group justify="flex-end" gap="xs">
                <Button variant="subtle" color="gray" onClick={closeModal} disabled={busy}>
                  {t("tenon.two_factor.cancel")}
                </Button>
                <Button type="submit" color={modal.kind === "disable" ? "red" : undefined} loading={busy}>
                  {modal.kind === "disable"
                    ? t("tenon.two_factor.disable_confirm")
                    : modal.kind === "rotate_password"
                      ? t("tenon.two_factor.next")
                      : t("tenon.two_factor.confirm")}
                </Button>
              </Group>
            </Stack>
          </form>
        )}
      </Modal>
    </Stack>
  )
}
