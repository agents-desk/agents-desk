import type { ConversationExternalBotCommand } from "@agents-desk/client/tenant"

/** BOT_COMMAND_PATTERN 匹配消息正文中的独立 Telegram 机器人命令（/cmd 或 /cmd@bot_username）。 */
export const BOT_COMMAND_PATTERN = /(^|[^a-zA-Z0-9_/@])(\/[a-zA-Z][a-zA-Z0-9_]{0,31}(?:@[a-zA-Z0-9_]{3,32})?)(?=$|[^a-zA-Z0-9_@/])/g

/** isSlashCommand 判断待发送文本是否以 Telegram 机器人斜杠命令开头（用于跳过自动翻译）。 */
export function isSlashCommand(text: string): boolean {
  return /^\/[a-zA-Z][a-zA-Z0-9_]{0,31}(?:@[a-zA-Z0-9_]{3,32})?(?:\s|$)/.test(text.trim())
}

/**
 * isLeadingSlashTrigger 判断输入框光标位置是否处于行首斜杠命令触发上下文：
 * 仅在开头键入 `/` 且尚未输入空格或换行时返回 true，避免网址或路径触发机器人命令菜单。
 */
export function isLeadingSlashTrigger(text: string, caret: number): boolean {
  const safeCaret = Math.max(0, Math.min(caret, text.length))
  const before = text.slice(0, safeCaret)
  const trimmedStart = before.replace(/^[ \t]+/, "")
  if (!trimmedStart.startsWith("/")) return false
  return !/\s/.test(trimmedStart)
}

/** hasMultipleBots 判断群内命令是否来自多个不同机器人。 */
export function hasMultipleBots(commands: readonly ConversationExternalBotCommand[]): boolean {
  const bots = new Set<string>()
  for (const item of commands) {
    bots.add(item.bot_id || item.bot_username || item.bot_name)
    if (bots.size > 1) return true
  }
  return false
}

/**
 * formatBotCommand 按 Telegram 群聊规则生成要发送或填入的命令文本：
 * 群内存在多个机器人（或同名命令冲突）且机器人有 @username 时拼接为 `/cmd@username`，否则使用 `/cmd`。
 */
export function formatBotCommand(
  cmd: ConversationExternalBotCommand,
  all: readonly ConversationExternalBotCommand[],
): string {
  const name = cmd.command.replace(/^\/+/, "").trim()
  const username = (cmd.bot_username ?? "").replace(/^@+/, "").trim()
  if (!username) return `/${name}`
  if (hasMultipleBots(all)) return `/${name}@${username}`
  const dup = all.filter((item) => item.command.toLowerCase() === name.toLowerCase()).length > 1
  return dup ? `/${name}@${username}` : `/${name}`
}

/**
 * matchBotCommands 按用户输入的前缀过滤并排序机器人命令：
 * 优先命令名前缀匹配，其次命令名子串、@机器人名、机器人显示名与描述包含匹配；空查询保持原序。
 */
export function matchBotCommands(
  commands: readonly ConversationExternalBotCommand[],
  rawQuery: string,
): ConversationExternalBotCommand[] {
  const q = rawQuery.trim().toLowerCase()
  if (!q) return [...commands]

  const atIndex = q.indexOf("@")
  if (atIndex >= 0) {
    const cmdPart = q.slice(0, atIndex)
    const botPart = q.slice(atIndex + 1)
    return commands.filter((item) => {
      const cmd = item.command.toLowerCase()
      const uname = (item.bot_username ?? "").toLowerCase()
      const bname = item.bot_name.toLowerCase()
      const cmdOk = !cmdPart || cmd.startsWith(cmdPart) || cmd.includes(cmdPart)
      const botOk = !botPart || uname.includes(botPart) || bname.includes(botPart)
      return cmdOk && botOk
    })
  }

  const prefix: ConversationExternalBotCommand[] = []
  const partial: ConversationExternalBotCommand[] = []
  for (const item of commands) {
    const cmd = item.command.toLowerCase()
    if (cmd.startsWith(q)) {
      prefix.push(item)
      continue
    }
    const uname = (item.bot_username ?? "").toLowerCase()
    const bname = item.bot_name.toLowerCase()
    const desc = item.description.toLowerCase()
    if (cmd.includes(q) || uname.includes(q) || bname.includes(q) || desc.includes(q)) {
      partial.push(item)
    }
  }
  return [...prefix, ...partial]
}

/** botCommandKey 为单条机器人命令生成稳定的列表键。 */
export function botCommandKey(cmd: ConversationExternalBotCommand, index?: number): string {
  const base = `${cmd.bot_id}:${cmd.command}`
  return index === undefined ? base : `${base}:${index}`
}
