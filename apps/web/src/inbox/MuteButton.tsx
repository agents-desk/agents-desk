import { ActionIcon, Tooltip } from "@mantine/core"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { IconBell, IconBellOff } from "@tabler/icons-react"
import { notifyError, notifySuccess, useT } from "@go-tenon/ui"
import type { ReactNode } from "react"
import { kit, tenantApi } from "../api"

/**
 * MuteButton 是会话/聊天/工单顶栏共用的静音免打扰开关：
 * 开启后普通新消息不再计入红标也不再触发声音或桌面提醒，但明确的 @我 仍穿透提醒。
 */
export function MuteButton({ id, muted }: { id: string; muted: boolean }): ReactNode {
  const t = useT()
  const queryClient = useQueryClient()
  const toggle = useMutation({
    mutationFn: (next: boolean) => tenantApi.conversation.mute(id, { muted: next }),
    onSuccess: (res) => {
      notifySuccess(t(res.muted ? "inbox.muted_done" : "inbox.unmuted_done"))
      void queryClient.invalidateQueries({ queryKey: kit.queries.conversation.key() })
      void queryClient.invalidateQueries({ queryKey: kit.queries.chat.key() })
      void queryClient.invalidateQueries({ queryKey: kit.queries.ticket.key() })
    },
    onError: (err) => notifyError(err),
  })

  const label = t(muted ? "inbox.unmute" : "inbox.mute")
  return (
    <Tooltip label={label}>
      <ActionIcon
        variant={muted ? "light" : "subtle"}
        color="gray"
        size="input-sm"
        loading={toggle.isPending}
        aria-label={label}
        aria-pressed={muted}
        onClick={() => toggle.mutate(!muted)}
      >
        {muted ? <IconBellOff size={16} /> : <IconBell size={16} />}
      </ActionIcon>
    </Tooltip>
  )
}
