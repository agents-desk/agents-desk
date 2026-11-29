import { afterEach, describe, expect, test } from "bun:test"
import type { ConversationAttachmentDTO } from "@agents-desk/client/widget"

/** 构造用于验证 media.ts 能力阶梯的模拟浏览器环境。 */
function installMediaEnv(options: {
  userAgent: string
  mobile?: boolean
  withAndroidBridge?: boolean
  capabilities?: string[]
  webShare?: { canShareFiles: boolean; abort?: boolean }
  clipboard?: boolean
}) {
  const androidPosted: unknown[] = []
  const copiedTexts: string[] = []
  const sharedPayloads: unknown[] = []
  const anchorClicks: Array<{ href: string; download: string; target: string }> = []
  const revokedUrls: string[] = []

  const win: Record<string, unknown> = {
    matchMedia: () => ({ matches: Boolean(options.mobile) }),
    agentsDesk: options.capabilities ? { capabilities: options.capabilities } : undefined,
  }
  if (options.withAndroidBridge) {
    win.AgentsDeskBridge = {
      postMessage: (raw: string) => androidPosted.push(JSON.parse(raw)),
    }
  }
  win.parent = win

  const nav: Record<string, unknown> = {
    userAgent: options.userAgent,
  }
  if (options.clipboard !== false) {
    nav.clipboard = {
      writeText: async (text: string) => {
        copiedTexts.push(text)
      },
    }
  }
  if (options.webShare) {
    nav.canShare = (data: { files?: File[] }) => Boolean(options.webShare?.canShareFiles && data.files?.length)
    nav.share = async (data: unknown) => {
      if (options.webShare?.abort) {
        const err = new Error("User cancelled")
        err.name = "AbortError"
        throw err
      }
      sharedPayloads.push(data)
    }
  }

  const body = {
    appendChild: () => {},
    removeChild: () => {},
  }

  Object.defineProperty(globalThis, "location", {
    value: { search: "", href: "https://desk.example.com/widget/", origin: "https://desk.example.com" },
    configurable: true,
    writable: true,
  })
  Object.defineProperty(globalThis, "window", { value: win, configurable: true, writable: true })
  Object.defineProperty(globalThis, "navigator", { value: nav, configurable: true, writable: true })
  Object.defineProperty(globalThis, "document", {
    value: {
      documentElement: { dataset: {} },
      referrer: "",
      body,
      createElement: (tag: string) => {
        if (tag === "a") {
          const anchor = {
            href: "",
            download: "",
            target: "",
            rel: "",
            style: {} as Record<string, string>,
            click: () => {
              anchorClicks.push({ href: anchor.href, download: anchor.download, target: anchor.target })
            },
          }
          return anchor
        }
        return { value: "", style: {}, setAttribute: () => {}, select: () => {}, setSelectionRange: () => {} }
      },
    },
    configurable: true,
    writable: true,
  })
  const origFetch = globalThis.fetch
  Object.defineProperty(globalThis, "fetch", {
    value: async () => ({
      ok: true,
      blob: async () => new Blob(["binary"], { type: "image/png" }),
    }),
    configurable: true,
    writable: true,
  })

  const origCreateObjectURL = URL.createObjectURL
  const origRevokeObjectURL = URL.revokeObjectURL
  URL.createObjectURL = () => "blob:mock-object-url"
  URL.revokeObjectURL = (u: string) => {
    revokedUrls.push(u)
  }

  return {
    androidPosted,
    copiedTexts,
    sharedPayloads,
    anchorClicks,
    revokedUrls,
    restore: () => {
      Object.defineProperty(globalThis, "fetch", { value: origFetch, configurable: true, writable: true })
      URL.createObjectURL = origCreateObjectURL
      URL.revokeObjectURL = origRevokeObjectURL
    },
  }
}

describe("widget media gallery and capability-aware actions", () => {
  let restoreUrl: (() => void) | undefined

  afterEach(() => {
    restoreUrl?.()
    restoreUrl = undefined
    delete (globalThis as Record<string, unknown>).window
    delete (globalThis as Record<string, unknown>).document
    delete (globalThis as Record<string, unknown>).location
    delete (globalThis as Record<string, unknown>).navigator
  })

  test("collectMediaGallery collects images and videos in order, deduplicates IDs, and keeps download_url", async () => {
    const env = installMediaEnv({ userAgent: "Mozilla/5.0 Chrome/126.0.0.0" })
    restoreUrl = env.restore
    const media = await import(`../src/chat/media.ts?case=collect`)

    const attachments: ConversationAttachmentDTO[] = [
      {
        id: "img-1",
        kind: "image",
        status: "ready",
        filename: "a.png",
        content_type: "image/png",
        size: 1200,
        url: "/w/ch-1/api/attachments/img-1/file?sig=1",
        download_url: "/w/ch-1/api/attachments/img-1/file?download=1&sig=2",
        thumb_url: "/w/ch-1/api/attachments/img-1/file?variant=thumb&sig=3",
      },
      {
        id: "aud-1",
        kind: "audio",
        status: "ready",
        filename: "voice.ogg",
        content_type: "audio/ogg",
        size: 500,
        url: "/w/ch-1/api/attachments/aud-1/file?sig=4",
      },
      {
        id: "vid-1",
        kind: "video",
        status: "ready",
        filename: "demo.mp4",
        content_type: "video/mp4",
        size: 8000,
        duration_ms: 12_000,
        url: "/w/ch-1/api/attachments/vid-1/file?sig=5",
        download_url: "/w/ch-1/api/attachments/vid-1/file?download=1&sig=6",
        thumb_url: "/w/ch-1/api/attachments/vid-1/file?variant=thumb&sig=7",
      },
      {
        id: "img-1",
        kind: "image",
        status: "ready",
        filename: "a.png",
        content_type: "image/png",
        size: 1200,
        url: "/w/ch-1/api/attachments/img-1/file?sig=1",
      },
    ]

    const gallery = media.collectMediaGallery([attachments])
    expect(gallery.map((g) => g.id)).toEqual(["img-1", "vid-1"])
    expect(gallery[0].downloadUrl).toBe("/w/ch-1/api/attachments/img-1/file?download=1&sig=2")
    expect(gallery[1].durationMs).toBe(12_000)
  })

  test("restricted Android WebView without bridge guides long-press for images and copies absolute link for videos", async () => {
    const env = installMediaEnv({
      userAgent:
        "Mozilla/5.0 (Linux; Android 13; SM-G991B; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/120.0.0.0 Mobile Safari/537.36",
      mobile: true,
    })
    restoreUrl = env.restore
    const media = await import(`../src/chat/media.ts?case=restricted-wv`)

    const imgOutcome = await media.saveMediaFile({
      kind: "image",
      url: "/w/ch-1/api/attachments/i1/file?sig=1",
      download_url: "/w/ch-1/api/attachments/i1/file?download=1&sig=2",
      filename: "receipt.png",
      mime: "image/png",
    })
    expect(imgOutcome).toBe("hint_long_press")

    const vidOutcome = await media.saveMediaFile({
      kind: "video",
      url: "/w/ch-1/api/attachments/v1/file?sig=3",
      download_url: "/w/ch-1/api/attachments/v1/file?download=1&sig=4",
      filename: "issue.mp4",
      mime: "video/mp4",
    })
    expect(vidOutcome).toBe("copied")
    expect(env.copiedTexts).toEqual(["https://desk.example.com/w/ch-1/api/attachments/v1/file?download=1&sig=4"])
  })

  test("mobile environment with Web Share API shares file directly and respects user cancel", async () => {
    const env = installMediaEnv({
      userAgent:
        "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Mobile Safari/537.36",
      mobile: true,
      webShare: { canShareFiles: true },
    })
    restoreUrl = env.restore
    const media = await import(`../src/chat/media.ts?case=web-share-ok`)

    const outcome = await media.saveMediaFile({
      kind: "image",
      url: "/w/ch-1/api/attachments/i1/file?sig=1",
      download_url: "/w/ch-1/api/attachments/i1/file?download=1&sig=2",
      filename: "shot.png",
      mime: "image/png",
      size: 2048,
    })
    expect(outcome).toBe("shared")
    expect(env.sharedPayloads.length).toBe(1)
  })

  test("desktop browser saves via same-page blob anchor without target=_blank", async () => {
    const env = installMediaEnv({
      userAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/126.0.0.0 Safari/537.36",
      mobile: false,
    })
    restoreUrl = env.restore
    const media = await import(`../src/chat/media.ts?case=desktop-blob`)

    const outcome = await media.saveMediaFile({
      kind: "image",
      url: "/w/ch-1/api/attachments/i1/file?sig=1",
      download_url: "/w/ch-1/api/attachments/i1/file?download=1&sig=2",
      filename: "invoice.png",
      mime: "image/png",
      size: 4096,
    })
    expect(outcome).toBe("saved")
    expect(env.anchorClicks).toEqual([{ href: "blob:mock-object-url", download: "invoice.png", target: "" }])
  })
})
