import type {
  TgaccountAccountDTO,
  TgaccountLoginMode,
  TgaccountLoginSessionDTO,
} from "@agents-desk/client/tenant"
import {
  Alert,
  Button,
  Center,
  Group,
  Loader,
  Modal,
  Paper,
  PasswordInput,
  SegmentedControl,
  Stack,
  Text,
  TextInput,
} from "@mantine/core"
import type { ErrorInfo } from "@go-tenon/client"
import { describeError } from "@go-tenon/client"
import { useMutation } from "@tanstack/react-query"
import { FormError, notifySuccess, useT } from "@go-tenon/ui"
import { type ReactNode, useEffect, useState } from "react"
import { tenantApi } from "../../api"

/** TelegramLoginModal 是绑定或原地重新授权 Telegram 个人号的交互向导，同时支持扫码登录与手机号验证码 + 两步验证登录。 */
export function TelegramLoginModal({
  opened,
  reconnectAccount,
  onClose,
  onConnected,
}: {
  opened: boolean
  reconnectAccount?: TgaccountAccountDTO | null
  onClose: () => void
  onConnected: (account: TgaccountAccountDTO) => void
}): ReactNode {
  const t = useT()
  const [mode, setMode] = useState<TgaccountLoginMode>("qr")
  const [name, setName] = useState("")
  const [phone, setPhone] = useState("")
  const [code, setCode] = useState("")
  const [password, setPassword] = useState("")
  const [session, setSession] = useState<TgaccountLoginSessionDTO | null>(null)
  const [formError, setFormError] = useState<ErrorInfo>()

  useEffect(() => {
    setFormError(undefined)
    if (!opened) {
      setMode("qr")
      setName("")
      setPhone("")
      setCode("")
      setPassword("")
      setSession(null)
    } else if (reconnectAccount) {
      setName(reconnectAccount.name)
    }
  }, [opened, reconnectAccount])

  const startLogin = useMutation({
    mutationFn: () =>
      tenantApi.tgaccount.loginStart({
        mode,
        name: name.trim() || undefined,
        phone: mode === "phone" ? phone.trim() : undefined,
        account_id: reconnectAccount?.id,
      }),
    onSuccess: (next) => {
      setFormError(undefined)
      setSession(next)
      if (next.step === "connected" && next.account) {
        notifySuccess(t("business_channels.tg_connected"))
        onConnected(next.account)
      }
    },
    onError: (err) => setFormError(describeError(err)),
  })

  const submitCode = useMutation({
    mutationFn: () => tenantApi.tgaccount.loginCode(session!.login_id, { code: code.trim() }),
    onSuccess: (next) => {
      setFormError(undefined)
      setCode("")
      setSession(next)
      if (next.step === "connected" && next.account) {
        notifySuccess(t("business_channels.tg_connected"))
        onConnected(next.account)
      }
    },
    onError: (err) => setFormError(describeError(err)),
  })

  const submitPassword = useMutation({
    mutationFn: () => tenantApi.tgaccount.loginPassword(session!.login_id, { password }),
    onSuccess: (next) => {
      setFormError(undefined)
      setPassword("")
      setSession(next)
      if (next.step === "connected" && next.account) {
        notifySuccess(t("business_channels.tg_connected"))
        onConnected(next.account)
      }
    },
    onError: (err) => setFormError(describeError(err)),
  })

  // 扫码等待期间每 2 秒轮询登录状态，自动刷新二维码或进入 2FA / 完成步骤
  useEffect(() => {
    if (!opened || !session || session.step !== "awaiting_qr") return
    let active = true
    const timer = setInterval(() => {
      void tenantApi.tgaccount
        .loginGet(session.login_id)
        .then((next) => {
          if (!active) return
          setSession(next)
          if (next.step === "connected" && next.account) {
            notifySuccess(t("business_channels.tg_connected"))
            onConnected(next.account)
          }
        })
        .catch(() => {})
    }, 2000)
    return () => {
      active = false
      clearInterval(timer)
    }
  }, [onConnected, opened, session, t])

  const modalTitle = reconnectAccount
    ? t("tg_studio.reauth_title", { name: reconnectAccount.name })
    : t("business_channels.tg_connect_title")

  return (
    <Modal opened={opened} onClose={onClose} closeOnClickOutside={false} title={modalTitle} size="md">
      {!session ? (
        <form
          noValidate
          onSubmit={(e) => {
            e.preventDefault()
            setFormError(undefined)
            startLogin.mutate()
          }}
        >
          <Stack gap="md">
            <FormError error={formError} />
            {reconnectAccount && (
              <Text size="xs" c="dimmed">
                {t("tg_studio.reauth_hint")}
              </Text>
            )}
            <SegmentedControl
              fullWidth
              value={mode}
              onChange={(v) => setMode(v as TgaccountLoginMode)}
              data={[
                { value: "qr", label: t("business_channels.tg_mode_qr") },
                { value: "phone", label: t("business_channels.tg_mode_phone") },
              ]}
            />
            {!reconnectAccount && (
              <TextInput
                label={t("business_channels.tg_account_name")}
                placeholder={t("business_channels.tg_account_name_placeholder")}
                value={name}
                onChange={(e) => setName(e.currentTarget.value)}
                maxLength={60}
              />
            )}
            {mode === "phone" && (
              <TextInput
                label={t("business_channels.tg_phone")}
                description={t("business_channels.tg_phone_hint")}
                placeholder="+8613800138000"
                value={phone}
                onChange={(e) => setPhone(e.currentTarget.value)}
                required
                data-autofocus
              />
            )}
            <Group justify="flex-end" gap="xs">
              <Button variant="default" onClick={onClose}>
                {t("common.cancel")}
              </Button>
              <Button
                type="submit"
                loading={startLogin.isPending}
                disabled={mode === "phone" && !phone.trim()}
              >
                {t(mode === "qr" ? "business_channels.tg_generate_qr" : "business_channels.tg_send_code")}
              </Button>
            </Group>
          </Stack>
        </form>
      ) : session.step === "awaiting_qr" ? (
        <Stack gap="md" align="center">
          {session.qr_data_url ? (
            <Paper withBorder p="sm" radius="md" bg="white">
              <img
                src={session.qr_data_url}
                alt={t("business_channels.tg_mode_qr")}
                width={220}
                height={220}
                style={{ display: "block", imageRendering: "pixelated" }}
              />
            </Paper>
          ) : (
            <Center h={220}>
              <Loader size="sm" />
            </Center>
          )}
          <Text size="sm" ta="center" c="dimmed">
            {t("business_channels.tg_qr_instructions")}
          </Text>
          <Group gap="xs">
            <Loader size={14} />
            <Text size="xs" c="dimmed">
              {t("business_channels.tg_waiting_scan")}
            </Text>
          </Group>
          <Group justify="flex-end" w="100%" gap="xs">
            <Button variant="default" onClick={() => { setFormError(undefined); setSession(null) }}>
              {t("business_channels.tg_back")}
            </Button>
          </Group>
        </Stack>
      ) : session.step === "awaiting_code" ? (
        <form
          noValidate
          onSubmit={(e) => {
            e.preventDefault()
            if (!code.trim()) return
            setFormError(undefined)
            submitCode.mutate()
          }}
        >
          <Stack gap="md">
            <FormError error={formError} />
            <Text size="sm" c="dimmed">
              {t("business_channels.tg_code_hint")}
            </Text>
            <TextInput
              label={t("business_channels.tg_code")}
              placeholder="12345"
              value={code}
              onChange={(e) => setCode(e.currentTarget.value)}
              required
              data-autofocus
            />
            <Group justify="flex-end" gap="xs">
              <Button variant="default" onClick={() => { setFormError(undefined); setSession(null) }}>
                {t("business_channels.tg_back")}
              </Button>
              <Button type="submit" loading={submitCode.isPending} disabled={!code.trim()}>
                {t("business_channels.tg_verify")}
              </Button>
            </Group>
          </Stack>
        </form>
      ) : session.step === "awaiting_password" ? (
        <form
          noValidate
          onSubmit={(e) => {
            e.preventDefault()
            if (!password) return
            setFormError(undefined)
            submitPassword.mutate()
          }}
        >
          <Stack gap="md">
            <FormError error={formError} />
            <Text size="sm" c="dimmed">
              {session.password_hint
                ? t("business_channels.tg_password_hint_with_tip", { hint: session.password_hint })
                : t("business_channels.tg_password_hint")}
            </Text>
            <PasswordInput
              label={t("business_channels.tg_password")}
              value={password}
              onChange={(e) => setPassword(e.currentTarget.value)}
              required
              data-autofocus
            />
            <Group justify="flex-end" gap="xs">
              <Button variant="default" onClick={() => { setFormError(undefined); setSession(null) }}>
                {t("business_channels.tg_back")}
              </Button>
              <Button type="submit" loading={submitPassword.isPending} disabled={!password}>
                {t("business_channels.tg_verify")}
              </Button>
            </Group>
          </Stack>
        </form>
      ) : (
        <Stack gap="md">
          <Alert color="red" variant="light" title={t("business_channels.tg_login_failed")}>
            <Text size="sm">{session.error || t("business_channels.tg_login_failed")}</Text>
          </Alert>
          <Group justify="flex-end" gap="xs">
            <Button variant="default" onClick={onClose}>
              {t("common.cancel")}
            </Button>
            <Button onClick={() => { setFormError(undefined); setSession(null) }}>
              {t("business_channels.tg_retry")}
            </Button>
          </Group>
        </Stack>
      )}
    </Modal>
  )
}
