import type { ConversationChatDTO } from "@agents-desk/client/tenant"
import {
  ActionIcon,
  Avatar,
  Badge,
  Box,
  Button,
  Group,
  Indicator,
  Modal,
  MultiSelect,
  Select,
  Stack,
  Text,
  TextInput,
  Tooltip,
} from "@mantine/core"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { IconCrown, IconLogout, IconTrash, IconUserMinus, IconUserPlus, IconX } from "@tabler/icons-react"
import { confirm, Inspector, InspectorSection, notifyError, notifySuccess, PaneBody, PaneHeader, useT } from "@go-tenon/ui"
import { type FormEvent, type ReactNode, useEffect, useState } from "react"
import { kit, tenantApi } from "../api"
import { AiAssistantPanel, type DetailsAsideTab, DetailsAsideTabs, useAiWorkspaceEnabled } from "../components/ai-placeholders"
import { useMe, useMembers } from "../inbox/data"

/** GroupDetailsProps 是群聊右侧详情栏的设置。 */
interface GroupDetailsProps {
  chat: ConversationChatDTO
  onClose: () => void
  onLeft: () => void
}

/**
 * GroupDetails 是内部群聊的右侧内联详情栏内容：支持修改群名称、查看成员列表、邀请新成员，
 * 以及群主专属的移出成员、转让群主、解散群聊和带顺延交接的退出群聊流程。
 */
export function GroupDetails({ chat, onClose, onLeft }: GroupDetailsProps): ReactNode {
  const t = useT()
  const queryClient = useQueryClient()
  const me = useMe()
  const { list: allMembers } = useMembers()

  const [name, setName] = useState(chat.name)
  const [toAdd, setToAdd] = useState<string[]>([])
  const [asideTab, setAsideTab] = useState<DetailsAsideTab>("details")
  const [leaveModalOpened, setLeaveModalOpened] = useState(false)
  const [nextOwnerId, setNextOwnerId] = useState<string | null>(null)

  useEffect(() => {
    setName(chat.name)
    setToAdd([])
    setLeaveModalOpened(false)
    setNextOwnerId(null)
  }, [chat.id, chat.name])

  const invalidate = () => {
    void queryClient.invalidateQueries({ queryKey: kit.queries.chat.key() })
    void queryClient.invalidateQueries({ queryKey: [...kit.queries.conversation.key(), "timeline", chat.id] })
  }

  const rename = useMutation({
    mutationFn: () => tenantApi.chat.update(chat.id, { name: name.trim() }),
    onSuccess: () => {
      notifySuccess(t("common.saved"))
      invalidate()
    },
    onError: (err) => notifyError(err),
  })

  const addMembers = useMutation({
    mutationFn: () => tenantApi.chat.participantsAdd(chat.id, { member_ids: toAdd }),
    onSuccess: () => {
      setToAdd([])
      notifySuccess(t("chat.members_added"))
      invalidate()
    },
    onError: (err) => notifyError(err),
  })

  const removeMember = useMutation({
    mutationFn: (memberId: string) => tenantApi.chat.participantRemove(chat.id, "member", memberId),
    onSuccess: () => {
      notifySuccess(t("chat.member_removed"))
      invalidate()
    },
    onError: (err) => notifyError(err),
  })

  const transferOwner = useMutation({
    mutationFn: (ownerId: string) => tenantApi.chat.transferOwner(chat.id, { owner_id: ownerId }),
    onSuccess: () => {
      notifySuccess(t("chat.owner_transferred"))
      invalidate()
    },
    onError: (err) => notifyError(err),
  })

  const leave = useMutation({
    mutationFn: (preferredOwnerId?: string) =>
      tenantApi.chat.leave(chat.id, preferredOwnerId ? { next_owner_id: preferredOwnerId } : undefined),
    onSuccess: () => {
      setLeaveModalOpened(false)
      notifySuccess(t("chat.left_group"))
      void queryClient.invalidateQueries({ queryKey: kit.queries.chat.key() })
      onClose()
      onLeft()
    },
    onError: (err) => notifyError(err),
  })

  const disband = useMutation({
    mutationFn: () => tenantApi.chat.disband(chat.id),
    onSuccess: () => {
      notifySuccess(t("chat.disbanded"))
      void queryClient.invalidateQueries({ queryKey: kit.queries.chat.key() })
      onClose()
      onLeft()
    },
    onError: (err) => notifyError(err),
  })

  const participants = chat.participants ?? []
  const isOwner = Boolean(me.data?.id && chat.owner_id === me.data.id)
  const otherMembers = participants.filter((p) => p.type === "member" && p.id !== me.data?.id)
  const sortedParticipants = [...participants].sort((a, b) => {
    const aOwner = a.type === "member" && a.id === chat.owner_id ? 0 : 1
    const bOwner = b.type === "member" && b.id === chat.owner_id ? 0 : 1
    return aOwner - bOwner
  })
  const existingIds = new Set(participants.filter((p) => p.type === "member").map((p) => p.id))
  const addable = allMembers
    .filter((m) => !existingIds.has(m.id))
    .map((m) => ({ value: m.id, label: m.name }))
  const nextOwnerOptions = otherMembers.map((p) => ({
    value: p.id,
    label: p.name || t("chat.unnamed_member"),
  }))

  const onSaveName = (e: FormEvent) => {
    e.preventDefault()
    if (!name.trim() || name.trim() === chat.name) return
    rename.mutate()
  }

  const handleRemove = async (memberId: string, memberName: string) => {
    const ok = await confirm({
      title: t("chat.remove_member_confirm", { name: memberName }),
      message: t("chat.remove_member_message"),
      danger: true,
      confirmLabel: t("chat.remove_member"),
    })
    if (ok) removeMember.mutate(memberId)
  }

  const handleTransferOwner = async (memberId: string, memberName: string) => {
    const ok = await confirm({
      title: t("chat.transfer_owner_confirm", { name: memberName }),
      message: t("chat.transfer_owner_message"),
      confirmLabel: t("chat.transfer_owner"),
    })
    if (ok) transferOwner.mutate(memberId)
  }

  const handleLeave = async () => {
    if (isOwner && otherMembers.length > 0) {
      setNextOwnerId(otherMembers[0].id)
      setLeaveModalOpened(true)
      return
    }
    const lastMember = otherMembers.length === 0
    const ok = await confirm({
      title: t(lastMember ? "chat.leave_last_member_confirm" : "chat.leave_confirm"),
      message: t(lastMember ? "chat.leave_last_member_message" : "chat.leave_message"),
      danger: true,
      confirmLabel: t("chat.leave"),
    })
    if (ok) leave.mutate(undefined)
  }

  const handleDisband = async () => {
    const ok = await confirm({
      title: t("chat.disband_confirm"),
      message: t("chat.disband_message"),
      danger: true,
      confirmLabel: t("chat.disband"),
    })
    if (ok) disband.mutate()
  }

  const aiEnabled = useAiWorkspaceEnabled()

  return (
    <Stack gap={0} h="100%" className="inbox-details">
      <PaneHeader
        title={t("chat.group_settings")}
        actions={
          <ActionIcon variant="subtle" color="gray" size="sm" aria-label={t("inbox.close_details")} onClick={onClose}>
            <IconX size={16} />
          </ActionIcon>
        }
      />
      <DetailsAsideTabs value={asideTab} onChange={setAsideTab} />

      <PaneBody>
        {aiEnabled && asideTab === "ai" ? (
          <AiAssistantPanel scene="chat" />
        ) : (
        <Inspector>
          <InspectorSection title={t("chat.group_info")} collapsible storeKey="chat-group-info">
            <form onSubmit={onSaveName}>
              <Stack gap="xs">
                <TextInput
                  label={t("chat.group_name")}
                  value={name}
                  onChange={(e) => setName(e.currentTarget.value)}
                  maxLength={80}
                />
                {name.trim() && name.trim() !== chat.name && (
                  <Group justify="flex-end">
                    <Button size="compact-xs" type="submit" loading={rename.isPending}>
                      {t("common.save")}
                    </Button>
                  </Group>
                )}
              </Stack>
            </form>
          </InspectorSection>

          <InspectorSection
            title={t("chat.group_members")}
            collapsible
            storeKey="chat-group-members"
            extra={
              <Text size="xs" c="dimmed" style={{ fontVariantNumeric: "tabular-nums" }}>
                {participants.length}
              </Text>
            }
          >
            <Stack gap="sm">
              {addable.length > 0 && (
                <Stack gap="xs">
                  <MultiSelect
                    placeholder={t("chat.pick_member_placeholder")}
                    aria-label={t("chat.add_members")}
                    value={toAdd}
                    onChange={setToAdd}
                    data={addable}
                    searchable
                    clearable
                  />
                  {toAdd.length > 0 && (
                    <Group justify="flex-end">
                      <Button size="compact-xs" leftSection={<IconUserPlus size={12} />} loading={addMembers.isPending} onClick={() => addMembers.mutate()}>
                        {t("chat.add_members_submit")}
                      </Button>
                    </Group>
                  )}
                </Stack>
              )}
              <Stack gap={8}>
                {sortedParticipants.map((p) => {
                  const isMe = p.type === "member" && p.id === me.data?.id
                  const isMemberOwner = p.type === "member" && p.id === chat.owner_id
                  const memberName = p.name || t(p.type === "member" ? "chat.unnamed_member" : "inbox.visitor")
                  return (
                    <Group key={`${p.type}:${p.id}`} gap="sm" wrap="nowrap">
                      <Indicator
                        size={8}
                        offset={2}
                        position="bottom-end"
                        color={p.status === "online" ? "green" : "gray"}
                        withBorder
                        disabled={p.type !== "member"}
                      >
                        <Avatar size={28} radius="xl" name={memberName} color="initials" src={p.avatar_url || undefined} />
                      </Indicator>
                      <Group gap={6} wrap="nowrap" style={{ flex: 1, minWidth: 0 }}>
                        <Text size="sm" truncate>
                          {memberName}
                        </Text>
                        {isMemberOwner && (
                          <Badge size="xs" variant="light" color="brand" style={{ flex: "none" }}>
                            {t("chat.owner_badge")}
                          </Badge>
                        )}
                        {isMe && (
                          <Badge size="xs" variant="light" color="gray" style={{ flex: "none" }}>
                            {t("inbox.you")}
                          </Badge>
                        )}
                      </Group>
                      {isOwner && !isMe && p.type === "member" && (
                        <Group gap={4} wrap="nowrap" style={{ flex: "none" }}>
                          <Tooltip label={t("chat.transfer_owner")} openDelay={250}>
                            <ActionIcon
                              size="sm"
                              variant="subtle"
                              color="gray"
                              aria-label={t("chat.transfer_owner")}
                              disabled={transferOwner.isPending || removeMember.isPending}
                              onClick={() => void handleTransferOwner(p.id, memberName)}
                            >
                              <IconCrown size={14} />
                            </ActionIcon>
                          </Tooltip>
                          <Tooltip label={t("chat.remove_member")} openDelay={250}>
                            <ActionIcon
                              size="sm"
                              variant="subtle"
                              color="gray"
                              aria-label={t("chat.remove_member")}
                              disabled={removeMember.isPending || transferOwner.isPending}
                              onClick={() => void handleRemove(p.id, memberName)}
                            >
                              <IconUserMinus size={14} />
                            </ActionIcon>
                          </Tooltip>
                        </Group>
                      )}
                    </Group>
                  )
                })}
              </Stack>
            </Stack>
          </InspectorSection>

          <Box px="var(--tn-pane-px)" py="md">
            <Stack gap="xs">
              <Button fullWidth variant="light" color="red" leftSection={<IconLogout size={16} />} loading={leave.isPending} onClick={() => void handleLeave()}>
                {t("chat.leave")}
              </Button>
              {isOwner && (
                <Button fullWidth variant="subtle" color="red" leftSection={<IconTrash size={16} />} loading={disband.isPending} onClick={() => void handleDisband()}>
                  {t("chat.disband")}
                </Button>
              )}
            </Stack>
          </Box>
        </Inspector>
        )}
      </PaneBody>

      <Modal
        opened={leaveModalOpened}
        onClose={() => setLeaveModalOpened(false)}
        title={t("chat.leave_confirm")}
        centered
        size="sm"
      >
        <Stack gap="md">
          <Text size="sm" c="dimmed">
            {t("chat.leave_owner_message")}
          </Text>
          <Select
            label={t("chat.leave_next_owner_label")}
            data={nextOwnerOptions}
            value={nextOwnerId}
            onChange={setNextOwnerId}
            allowDeselect={false}
          />
          <Group justify="flex-end" gap="xs">
            <Button variant="default" size="sm" onClick={() => setLeaveModalOpened(false)} disabled={leave.isPending}>
              {t("inbox.cancel")}
            </Button>
            <Button color="red" size="sm" loading={leave.isPending} onClick={() => leave.mutate(nextOwnerId ?? undefined)}>
              {t("chat.leave")}
            </Button>
          </Group>
        </Stack>
      </Modal>
    </Stack>
  )
}
