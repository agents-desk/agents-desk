import { describe, expect, test } from "bun:test"
import type { ConversationPrompt } from "@agents-desk/client/widget"
import { promptText } from "../src/chat/Prompt"
import { createWidgetI18n, type LocaleLoader } from "../src/i18n"
import hi from "../src/locales/hi.json"
import zhCN from "../src/locales/zh-CN.json"

/** createDeferred 返回可手动控制的异步 Promise，用于精确验证语种包加载时序。 */
function createDeferred<T>() {
  let resolve!: (value: T) => void
  let reject!: (reason?: unknown) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

describe("widget i18n locale loading", () => {
  test("loads built-in zh-CN, zh-TW, hi, and hi-Latn locales via dynamic import", async () => {
    const ctrl = createWidgetI18n({ browserLanguages: () => ["zh-CN"] })

    await ctrl.initWidgetLanguage({})
    expect(ctrl.i18n.language()).toBe("zh-CN")
    expect(ctrl.i18n.requestedLanguage()).toBe("zh-CN")
    expect(ctrl.i18n.t("prompt.reply_time_closed", { time: "11月30日周一 09:00" })).toBe(
      "当前为非工作时间，我们将在 11月30日周一 09:00 恢复工作后尽快回复。",
    )

    await ctrl.applyHostCommandLanguage("zh-HK")
    expect(ctrl.i18n.language()).toBe("zh-TW")
    expect(ctrl.i18n.t("prompt.reply_time_closed", { time: "11月30日週一 09:00" })).toContain("目前為非服務時間")

    await ctrl.applyHostCommandLanguage("hi")
    expect(ctrl.i18n.language()).toBe("hi")
    expect(ctrl.i18n.t("prompt.reply_time_closed", { time: "09:00" })).toContain("हम इस समय कार्य समय से बाहर हैं")

    await ctrl.applyHostCommandLanguage("hi-Latn")
    expect(ctrl.i18n.language()).toBe("hi-Latn")
    expect(ctrl.i18n.t("prompt.reply_time_closed", { time: "09:00" })).toContain("Abhi working hours nahi hain")
  })

  test("keeps language and messages synchronized until async locale resolves and notifies snapshot change", async () => {
    const zhDeferred = createDeferred<{ default: Record<string, string> }>()
    const loaders: Record<string, LocaleLoader> = {
      "zh-CN": () => zhDeferred.promise,
    }
    const ctrl = createWidgetI18n({ loaders, browserLanguages: () => ["zh-CN"] })

    const snapshots: Array<{ ui: string; requested: string }> = []
    ctrl.i18n.subscribe(() => {
      snapshots.push({ ui: ctrl.i18n.language(), requested: ctrl.i18n.requestedLanguage() })
    })

    const loading = ctrl.initWidgetLanguage({})

    // 语种包尚未加载完成：requestedLanguage 立即更新供请求头使用，language 保持已就绪的 en，避免英文模板混入中文日期
    expect(ctrl.i18n.requestedLanguage()).toBe("zh-CN")
    expect(ctrl.i18n.headers()).toEqual({ "Accept-Language": "zh-CN" })
    expect(ctrl.i18n.language()).toBe("en")

    const closedPrompt: ConversationPrompt = {
      kind: "reply_time_closed",
      params: { next_open_at: "2026-11-30T09:00:00+08:00", time_zone: "Asia/Shanghai" },
    }
    const beforeLoad = promptText(closedPrompt, "", ctrl.i18n.language(), ctrl.i18n.t)
    expect(beforeLoad).toContain("We're currently outside business hours.")
    expect(beforeLoad).not.toContain("月")

    zhDeferred.resolve({ default: zhCN })
    await loading

    // 语种包加载完成：language 原子切换到 zh-CN，订阅者收到 en -> zh-CN 快照变更
    expect(ctrl.i18n.language()).toBe("zh-CN")
    expect(snapshots).toEqual([
      { ui: "en", requested: "zh-CN" },
      { ui: "zh-CN", requested: "zh-CN" },
    ])

    const afterLoad = promptText(closedPrompt, "", ctrl.i18n.language(), ctrl.i18n.t)
    expect(afterLoad).toContain("当前为非工作时间")
    expect(afterLoad).toContain("月")
    expect(afterLoad).not.toContain("outside business hours")

    // 再次切回已缓存语种时立即同步生效
    await ctrl.applyHostCommandLanguage("en")
    expect(ctrl.i18n.language()).toBe("en")
    await ctrl.applyHostCommandLanguage("zh-CN")
    expect(ctrl.i18n.language()).toBe("zh-CN")
  })

  test("ignores stale async locale loads when target language changes mid-flight", async () => {
    const zhDeferred = createDeferred<{ default: Record<string, string> }>()
    const hiDeferred = createDeferred<{ default: Record<string, string> }>()
    const loaders: Record<string, LocaleLoader> = {
      "zh-CN": () => zhDeferred.promise,
      hi: () => hiDeferred.promise,
    }
    const ctrl = createWidgetI18n({ loaders, browserLanguages: () => [] })

    const first = ctrl.applyHostCommandLanguage("zh-CN")
    const second = ctrl.applyHostCommandLanguage("hi")

    hiDeferred.resolve({ default: hi })
    await second
    expect(ctrl.i18n.language()).toBe("hi")

    // 较早发起的 zh-CN 随后到达，不应覆盖当前目标语种 hi
    zhDeferred.resolve({ default: zhCN })
    await first
    expect(ctrl.i18n.language()).toBe("hi")
    expect(ctrl.i18n.t("prompt.reply_time_closed_unknown")).toContain("हम इस समय कार्य समय से बाहर हैं")
  })
})
