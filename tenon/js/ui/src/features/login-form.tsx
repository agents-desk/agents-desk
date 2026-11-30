// 登录表单（LoginForm）与两步邮箱验证码重置密码表单（ForgotPasswordForm）。
// 放在 CenteredAuthLayout、SplitAuthLayout 等认证页布局中，字段错误显示在输入框下，全局错误显示在表单顶部。

import { Alert, Anchor, Button, Group, PasswordInput, PinInput, Stack, Text, TextInput } from "@mantine/core"
import { IconAlertTriangle, IconLock, IconMail } from "@tabler/icons-react"
import { type FormEvent, type ReactNode, useEffect, useState } from "react"
import { useApp } from "../app/app"
import { notifySuccess } from "../components/feedback"
import { FormError } from "../components/form/form"
import { serverErrors } from "../components/form/rules"
import { useText } from "../i18n/i18n"
import {
  asTwoFactorChallenge,
  RecoveryCodesPanel,
  TotpQrStep,
  type TwoFactorCodesData,
  type TwoFactorLoginResult,
  type TwoFactorSetupData,
  toErrorInfo,
} from "./two-factor"

/** LoginForm 当前所处的登录步骤。 */
export type LoginFormStep = "credentials" | "two_factor" | "enroll" | "recovery_codes"

/** LoginForm 的选项。 */
export interface LoginFormProps {
  /** 调用应用的登录接口：一步登录时写入会话 cookie，需二次验证或强制绑定时返回对应的挑战对象。 */
  login: (values: { email: string; password: string }) => Promise<unknown>
  /** 提交两步认证验证码或恢复码，验证通过后服务端写入会话 cookie。 */
  verifyTwoFactor?: (values: { pending: string; code: string }) => Promise<unknown>
  /** 强制开启两步认证时提交 6 位动态码，服务端启用两步认证并写入会话 cookie，返回 8 个恢复码。 */
  completeEnroll?: (values: { enroll: string; code: string }) => Promise<TwoFactorCodesData>
  /** 外部（例如 DevSignIn）触发的两步认证或强制绑定挑战。 */
  challenge?: TwoFactorLoginResult | null
  /** 步骤切换时的通知回调。 */
  onStepChange?: (step: LoginFormStep) => void
  /** 返回账号密码输入时的回调，用于清理外部传入的 challenge。 */
  onResetChallenge?: () => void
  /** 登录前想去的页面（登录页的 ?redirect=），登录后回到这里。 */
  redirect?: string
  /** “忘记密码”链接，例如 <AnchorLink to="/forgot">忘记密码？</AnchorLink>。 */
  forgot?: ReactNode
  /** 自定义邮箱输入框标签，默认 tenon.login.email。 */
  emailLabel?: string
  /** 邮箱输入框占位文字。 */
  emailPlaceholder?: string
  /** 自定义提交按钮文案，默认 tenon.login.submit。 */
  submitLabel?: string
  /** 提交按钮尺寸，默认使用 Mantine 默认尺寸。 */
  submitSize?: "xs" | "sm" | "md" | "lg"
  /** 是否在邮箱与密码输入框左侧显示图标（邮箱与锁图标）。 */
  leftIcons?: boolean
}

type FlowState =
  | { kind: "credentials" }
  | { kind: "two_factor"; pending: string; useRecovery: boolean }
  | { kind: "enroll"; enroll: string; totp: TwoFactorSetupData }
  | { kind: "recovery_codes"; codes: string[] }

/** 邮箱和密码登录：支持一步登录、两步认证验证码/恢复码输入及强制首次绑定谷歌验证器。 */
export function LoginForm({
  login,
  verifyTwoFactor,
  completeEnroll,
  challenge,
  onStepChange,
  onResetChallenge,
  redirect,
  forgot,
  emailLabel,
  emailPlaceholder,
  submitLabel,
  submitSize,
  leftIcons = false,
}: LoginFormProps): ReactNode {
  const app = useApp()
  const t = useText()
  const [email, setEmail] = useState("")
  const [password, setPassword] = useState("")
  const [code, setCode] = useState("")
  const [flow, setFlow] = useState<FlowState>({ kind: "credentials" })
  const [errors, setErrors] = useState<ReturnType<typeof serverErrors>>({ fields: {} })
  const [pending, setPending] = useState(false)

  useEffect(() => {
    const c = asTwoFactorChallenge(challenge)
    if (!c) return
    setCode("")
    setErrors({ fields: {} })
    if (c.status === "two_factor_required" && c.pending) {
      setFlow({ kind: "two_factor", pending: c.pending, useRecovery: false })
    } else if (c.status === "enroll_required" && c.enroll && c.totp) {
      setFlow({ kind: "enroll", enroll: c.enroll, totp: c.totp })
    }
  }, [challenge])

  useEffect(() => {
    onStepChange?.(flow.kind)
  }, [flow.kind, onStepChange])

  const backToCredentials = () => {
    setFlow({ kind: "credentials" })
    setCode("")
    setErrors({ fields: {} })
    onResetChallenge?.()
  }

  const finishSignIn = async () => {
    setPending(true)
    try {
      await app.session.signIn()
      await app.redirectAfterSignIn(redirect)
    } catch (err) {
      setErrors(serverErrors(err))
    } finally {
      setPending(false)
    }
  }

  const submitCredentials = async (e: FormEvent) => {
    e.preventDefault()
    setPending(true)
    setErrors({ fields: {} })
    try {
      const result = await login({ email, password })
      const next = asTwoFactorChallenge(result)
      if (next?.status === "two_factor_required" && next.pending) {
        setCode("")
        setFlow({ kind: "two_factor", pending: next.pending, useRecovery: false })
        return
      }
      if (next?.status === "enroll_required" && next.enroll && next.totp) {
        setCode("")
        setFlow({ kind: "enroll", enroll: next.enroll, totp: next.totp })
        return
      }
      await app.session.signIn()
      await app.redirectAfterSignIn(redirect)
    } catch (err) {
      setErrors(serverErrors(err))
    } finally {
      setPending(false)
    }
  }

  const submitTwoFactor = async (e: FormEvent) => {
    e.preventDefault()
    if (flow.kind !== "two_factor" || !verifyTwoFactor) return
    const trimmed = code.trim()
    if (!trimmed) {
      setErrors({
        fields: {},
        form: toErrorInfo(
          flow.useRecovery ? t("tenon.two_factor.recovery_code_required") : t("tenon.two_factor.code_required"),
        ),
      })
      return
    }
    setPending(true)
    setErrors({ fields: {} })
    try {
      await verifyTwoFactor({ pending: flow.pending, code: trimmed })
      await app.session.signIn()
      await app.redirectAfterSignIn(redirect)
    } catch (err) {
      setErrors(serverErrors(err))
    } finally {
      setPending(false)
    }
  }

  const submitEnroll = async (totpCode: string) => {
    if (flow.kind !== "enroll" || !completeEnroll) return
    setPending(true)
    setErrors({ fields: {} })
    try {
      const res = await completeEnroll({ enroll: flow.enroll, code: totpCode })
      setFlow({ kind: "recovery_codes", codes: res.recovery_codes })
    } catch (err) {
      setErrors(serverErrors(err))
    } finally {
      setPending(false)
    }
  }

  const codeError = errors.fields.code ? toErrorInfo(errors.fields.code, errors.form?.requestId) : errors.form

  if (flow.kind === "two_factor") {
    return (
      <form onSubmit={submitTwoFactor} noValidate>
        <Stack gap="md">
          <FormError error={codeError} />
          <Text size="sm" c="dimmed">
            {flow.useRecovery
              ? t("tenon.two_factor.verify_recovery_description")
              : t("tenon.two_factor.verify_description")}
          </Text>
          {flow.useRecovery ? (
            <TextInput
              label={t("tenon.two_factor.recovery_code_label")}
              placeholder={t("tenon.two_factor.recovery_code_placeholder")}
              required
              autoFocus
              autoComplete="one-time-code"
              value={code}
              onChange={(e) => {
                setCode(e.currentTarget.value)
                if (errors.form || errors.fields.code) setErrors({ fields: {} })
              }}
            />
          ) : (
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
                onChange={(v) => {
                  setCode(v)
                  if (errors.form || errors.fields.code) setErrors({ fields: {} })
                }}
              />
            </Stack>
          )}
          <Button type="submit" loading={pending} fullWidth size={submitSize} mt="xs">
            {t("tenon.two_factor.verify_submit")}
          </Button>
          <Group justify="space-between" wrap="wrap" gap="xs">
            <Anchor
              component="button"
              type="button"
              size="xs"
              c="dimmed"
              onClick={() => {
                setCode("")
                setErrors({ fields: {} })
                setFlow({ ...flow, useRecovery: !flow.useRecovery })
              }}
            >
              {flow.useRecovery ? t("tenon.two_factor.use_totp_code") : t("tenon.two_factor.use_recovery_code")}
            </Anchor>
            <Anchor component="button" type="button" size="xs" c="dimmed" onClick={backToCredentials}>
              {t("tenon.two_factor.back_to_login")}
            </Anchor>
          </Group>
        </Stack>
      </form>
    )
  }

  if (flow.kind === "enroll") {
    return (
      <Stack gap="md">
        <Alert color="deep-orange" variant="light" icon={<IconAlertTriangle size={16} />}>
          {t("tenon.two_factor.enroll_notice")}
        </Alert>
        <TotpQrStep
          setup={flow.totp}
          onSubmit={submitEnroll}
          submitLabel={t("tenon.two_factor.confirm_enable")}
          submitSize={submitSize}
          loading={pending}
          error={codeError}
          onCodeChange={() => {
            if (errors.form || errors.fields.code) setErrors({ fields: {} })
          }}
          secondaryAction={
            <Anchor component="button" type="button" size="xs" c="dimmed" onClick={backToCredentials}>
              {t("tenon.two_factor.back_to_login")}
            </Anchor>
          }
        />
      </Stack>
    )
  }

  if (flow.kind === "recovery_codes") {
    return (
      <Stack gap="md">
        <FormError error={errors.form} />
        <RecoveryCodesPanel
          codes={flow.codes}
          doneLabel={t("tenon.two_factor.enroll_continue")}
          loading={pending}
          onDone={finishSignIn}
        />
      </Stack>
    )
  }

  return (
    <form onSubmit={submitCredentials} noValidate>
      <Stack gap="md">
        <FormError error={errors.form} />
        <TextInput
          label={emailLabel ?? t("tenon.login.email")}
          placeholder={emailPlaceholder}
          type="email"
          autoComplete="username"
          leftSection={leftIcons ? <IconMail size={16} stroke={1.6} /> : undefined}
          required
          autoFocus
          value={email}
          onChange={(e) => {
            setEmail(e.currentTarget.value)
            if (errors.fields.email) setErrors((prev) => ({ ...prev, fields: { ...prev.fields, email: "" } }))
          }}
          error={errors.fields.email}
        />
        <PasswordInput
          label={t("tenon.login.password")}
          autoComplete="current-password"
          leftSection={leftIcons ? <IconLock size={16} stroke={1.6} /> : undefined}
          required
          value={password}
          onChange={(e) => {
            setPassword(e.currentTarget.value)
            if (errors.fields.password) setErrors((prev) => ({ ...prev, fields: { ...prev.fields, password: "" } }))
          }}
          error={errors.fields.password}
        />
        {forgot && (
          <Text size="sm" ta="right" mt={-8}>
            {forgot}
          </Text>
        )}
        <Button type="submit" loading={pending} fullWidth size={submitSize} mt="xs">
          {submitLabel ?? t("tenon.login.submit")}
        </Button>
      </Stack>
    </form>
  )
}

/** ForgotPasswordForm 的选项。 */
export interface ForgotPasswordFormProps {
  /** 第一步：向邮箱发送重置密码验证码，返回用于校验的 request_id。 */
  sendCode: (values: { email: string }) => Promise<{ request_id: string }>
  /** 第二步：提交 request_id、验证码与新密码完成重置。 */
  reset: (values: { request_id: string; code: string; password: string }) => Promise<unknown>
  /** 重置成功后触发（默认已弹出成功提示）；未传时回退调用 onBack。 */
  onSuccess?: () => void
  /** 点击“返回登录”回调。 */
  onBack?: () => void
  /** 预设邮箱地址。 */
  initialEmail?: string
  /** 邮箱输入框占位文字。 */
  emailPlaceholder?: string
  /** 提交按钮尺寸。 */
  submitSize?: "xs" | "sm" | "md" | "lg"
  /** 是否在输入框左侧显示图标。 */
  leftIcons?: boolean
}

/** 两步忘记密码表单：先发送邮箱验证码，再输入验证码与新密码完成重置。 */
export function ForgotPasswordForm({
  sendCode,
  reset,
  onSuccess,
  onBack,
  initialEmail = "",
  emailPlaceholder,
  submitSize,
  leftIcons = true,
}: ForgotPasswordFormProps): ReactNode {
  const t = useText()
  const [step, setStep] = useState<"email" | "reset">("email")
  const [email, setEmail] = useState(initialEmail)
  const [requestId, setRequestId] = useState("")
  const [code, setCode] = useState("")
  const [password, setPassword] = useState("")
  const [confirmPassword, setConfirmPassword] = useState("")
  const [pending, setPending] = useState(false)
  const [errors, setErrors] = useState<ReturnType<typeof serverErrors>>({ fields: {} })

  const submitEmail = async (e: FormEvent) => {
    e.preventDefault()
    const normalized = email.trim().toLowerCase()
    if (!normalized) {
      setErrors({ fields: { email: t("tenon.forgot_password.email_required") } })
      return
    }
    if (!/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(normalized)) {
      setErrors({ fields: { email: t("tenon.forgot_password.email_invalid") } })
      return
    }
    setPending(true)
    setErrors({ fields: {} })
    try {
      const res = await sendCode({ email: normalized })
      setRequestId(res.request_id)
      setStep("reset")
    } catch (err) {
      setErrors(serverErrors(err))
    } finally {
      setPending(false)
    }
  }

  const submitReset = async (e: FormEvent) => {
    e.preventDefault()
    const nextFields: Record<string, string> = {}
    if (!code.trim()) nextFields.code = t("tenon.forgot_password.code_required")
    if (password.length < 8) nextFields.password = t("tenon.password.rule")
    if (password !== confirmPassword) nextFields.confirm = t("tenon.password.mismatch")
    if (Object.keys(nextFields).length > 0) {
      setErrors({ fields: nextFields })
      return
    }
    setPending(true)
    setErrors({ fields: {} })
    try {
      await reset({ request_id: requestId, code: code.trim(), password })
      notifySuccess(t("tenon.forgot_password.success"))
      if (onSuccess) {
        onSuccess()
      } else {
        onBack?.()
      }
    } catch (err) {
      setErrors(serverErrors(err))
    } finally {
      setPending(false)
    }
  }

  const clearFieldError = (field: string) => {
    setErrors((prev) => {
      if (!prev.fields[field]) return prev
      const next = { ...prev.fields }
      delete next[field]
      return { ...prev, fields: next }
    })
  }

  if (step === "email") {
    return (
      <form onSubmit={submitEmail} noValidate>
        <Stack gap="md">
          <Text size="sm" c="dimmed">
            {t("tenon.forgot_password.description")}
          </Text>
          <FormError error={errors.form} />
          <TextInput
            label={t("tenon.forgot_password.email")}
            placeholder={emailPlaceholder}
            type="email"
            autoComplete="email"
            leftSection={leftIcons ? <IconMail size={16} stroke={1.6} /> : undefined}
            required
            autoFocus
            value={email}
            onChange={(e) => {
              setEmail(e.currentTarget.value)
              clearFieldError("email")
            }}
            error={errors.fields.email}
          />
          <Button type="submit" loading={pending} fullWidth size={submitSize}>
            {t("tenon.forgot_password.submit_email")}
          </Button>
          {onBack && (
            <Group justify="center">
              <Anchor component="button" type="button" size="sm" c="dimmed" onClick={onBack}>
                {t("tenon.forgot_password.back")}
              </Anchor>
            </Group>
          )}
        </Stack>
      </form>
    )
  }

  return (
    <form onSubmit={submitReset} noValidate>
      <Stack gap="md">
        <Text size="sm" c="dimmed">
          {t("tenon.forgot_password.sent", { email: email.trim().toLowerCase() })}
        </Text>
        <FormError error={errors.form} />
        <TextInput
          label={t("tenon.forgot_password.code")}
          autoComplete="one-time-code"
          required
          autoFocus
          value={code}
          onChange={(e) => {
            setCode(e.currentTarget.value)
            clearFieldError("code")
          }}
          error={errors.fields.code}
        />
        <PasswordInput
          label={t("tenon.password.new")}
          description={t("tenon.password.rule")}
          autoComplete="new-password"
          leftSection={leftIcons ? <IconLock size={16} stroke={1.6} /> : undefined}
          required
          value={password}
          onChange={(e) => {
            setPassword(e.currentTarget.value)
            clearFieldError("password")
          }}
          error={errors.fields.password}
        />
        <PasswordInput
          label={t("tenon.password.confirm")}
          autoComplete="new-password"
          leftSection={leftIcons ? <IconLock size={16} stroke={1.6} /> : undefined}
          required
          value={confirmPassword}
          onChange={(e) => {
            setConfirmPassword(e.currentTarget.value)
            clearFieldError("confirm")
          }}
          error={errors.fields.confirm}
        />
        <Button type="submit" loading={pending} fullWidth size={submitSize}>
          {t("tenon.forgot_password.submit_reset")}
        </Button>
        <Group justify="space-between">
          <Anchor
            component="button"
            type="button"
            size="sm"
            c="dimmed"
            onClick={() => {
              setErrors({ fields: {} })
              setStep("email")
            }}
          >
            {t("tenon.forgot_password.resend")}
          </Anchor>
          {onBack && (
            <Anchor component="button" type="button" size="sm" c="dimmed" onClick={onBack}>
              {t("tenon.forgot_password.back")}
            </Anchor>
          )}
        </Group>
      </Stack>
    </form>
  )
}
