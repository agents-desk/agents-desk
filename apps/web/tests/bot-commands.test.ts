import { describe, expect, test } from "bun:test"
import type { ConversationExternalBotCommand } from "@agents-desk/client/tenant"
import {
  BOT_COMMAND_PATTERN,
  formatBotCommand,
  hasMultipleBots,
  isLeadingSlashTrigger,
  isSlashCommand,
  matchBotCommands,
} from "../src/chat/bot-commands"

const singleBot: ConversationExternalBotCommand[] = [
  { command: "start", description: "启动机器人", bot_id: "tg:user:1", bot_name: "Order Bot", bot_username: "order_bot" },
  { command: "balance", description: "查询余额", bot_id: "tg:user:1", bot_name: "Order Bot", bot_username: "order_bot" },
  { command: "help", description: "查看使用帮助", bot_id: "tg:user:1", bot_name: "Order Bot", bot_username: "order_bot" },
]

const multiBots: ConversationExternalBotCommand[] = [
  ...singleBot,
  { command: "help", description: "运维帮助", bot_id: "tg:user:2", bot_name: "Ops Bot", bot_username: "ops_bot" },
  { command: "status", description: "系统状态", bot_id: "tg:user:2", bot_name: "Ops Bot", bot_username: "ops_bot" },
]

describe("bot-commands", () => {
  test("formatBotCommand 按单/多机器人规则决定是否拼接 @username", () => {
    expect(hasMultipleBots(singleBot)).toBe(false)
    expect(hasMultipleBots(multiBots)).toBe(true)

    expect(formatBotCommand(singleBot[0], singleBot)).toBe("/start")
    expect(formatBotCommand(multiBots[2], multiBots)).toBe("/help@order_bot")
    expect(formatBotCommand(multiBots[3], multiBots)).toBe("/help@ops_bot")
    expect(formatBotCommand(multiBots[4], multiBots)).toBe("/status@ops_bot")

    const noUsername: ConversationExternalBotCommand = {
      command: "ping",
      description: "",
      bot_id: "tg:user:3",
      bot_name: "Anon Bot",
    }
    expect(formatBotCommand(noUsername, [...multiBots, noUsername])).toBe("/ping")
  })

  test("matchBotCommands 前缀优先且支持按描述与 @机器人名过滤", () => {
    expect(matchBotCommands(multiBots, "").map((c) => c.command)).toEqual(["start", "balance", "help", "help", "status"])
    expect(matchBotCommands(multiBots, "st").map((c) => c.command)).toEqual(["start", "status"])
    expect(matchBotCommands(multiBots, "余额").map((c) => c.command)).toEqual(["balance"])
    expect(matchBotCommands(multiBots, "help@ops").map((c) => `${c.command}@${c.bot_username}`)).toEqual(["help@ops_bot"])
    expect(matchBotCommands(multiBots, "@ops").map((c) => c.command)).toEqual(["help", "status"])
  })

  test("isSlashCommand 识别斜杠命令以跳过自动翻译", () => {
    expect(isSlashCommand("/start")).toBe(true)
    expect(isSlashCommand("/query 12345")).toBe(true)
    expect(isSlashCommand("/help@ops_bot")).toBe(true)
    expect(isSlashCommand("  /status@ops_bot extra")).toBe(true)
    expect(isSlashCommand("/")).toBe(false)
    expect(isSlashCommand("hello /start")).toBe(false)
    expect(isSlashCommand("2026/11/30")).toBe(false)
  })

  test("isLeadingSlashTrigger 仅在输入框开头键入斜杠时触发", () => {
    expect(isLeadingSlashTrigger("/", 1)).toBe(true)
    expect(isLeadingSlashTrigger("/he", 3)).toBe(true)
    expect(isLeadingSlashTrigger("  /help@ops", 11)).toBe(true)
    expect(isLeadingSlashTrigger("/help arg", 9)).toBe(false)
    expect(isLeadingSlashTrigger("hello /help", 11)).toBe(false)
    expect(isLeadingSlashTrigger("https://a.com/help", 18)).toBe(false)
  })

  test("BOT_COMMAND_PATTERN 在消息正文中精准提取独立命令", () => {
    const text = "可用命令：/help 或 /status@ops_bot，不要误匹配 https://example.com/start 和 a/b"
    const found = [...text.matchAll(BOT_COMMAND_PATTERN)].map((m) => m[2])
    expect(found).toEqual(["/help", "/status@ops_bot"])
  })
})
