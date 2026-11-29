import { describe, expect, test } from "bun:test"
import type { ConversationAttachmentDTO } from "@agents-desk/client/widget"
import { collectMessageMedia, toMediaGalleryItem } from "../src/chat/media"

describe("widget message media collection", () => {
  test("collectMessageMedia orders images before videos, skips non-visual items, and deduplicates IDs", () => {
    const attachments: ConversationAttachmentDTO[] = [
      {
        id: "vid-1",
        file_id: "f-vid-1",
        kind: "video",
        status: "ready",
        filename: "clip1.mp4",
        content_type: "video/mp4",
        size: 4096,
        duration_ms: 8500,
        url: "/w/ch/api/attachments/vid-1/file",
        thumb_url: "/w/ch/api/attachments/vid-1/file?variant=thumb",
      },
      {
        id: "img-1",
        file_id: "f-img-1",
        kind: "image",
        status: "ready",
        filename: "photo.png",
        content_type: "image/png",
        size: 2048,
        url: "/w/ch/api/attachments/img-1/file",
      },
      {
        id: "doc-1",
        file_id: "f-doc-1",
        kind: "file",
        status: "ready",
        filename: "invoice.pdf",
        content_type: "application/pdf",
        size: 1024,
        url: "/w/ch/api/attachments/doc-1/file",
      },
      {
        id: "vid-2",
        file_id: "f-vid-2",
        kind: "video",
        status: "ready",
        filename: "clip2.mp4",
        content_type: "video/mp4",
        size: 5120,
        url: "/w/ch/api/attachments/vid-2/file",
      },
      {
        id: "img-1",
        file_id: "f-img-1",
        kind: "image",
        status: "ready",
        filename: "photo.png",
        content_type: "image/png",
        size: 2048,
        url: "/w/ch/api/attachments/img-1/file",
      },
      {
        id: "pending-vid",
        file_id: "f-pending",
        kind: "video",
        status: "pending",
        filename: "loading.mp4",
        content_type: "video/mp4",
        size: 1024,
      },
    ]

    const gallery = collectMessageMedia(attachments)
    expect(gallery.map((g) => g.id)).toEqual(["img-1", "vid-1", "vid-2"])
    expect(gallery[0]).toEqual({
      id: "img-1",
      kind: "image",
      url: "/w/ch/api/attachments/img-1/file",
      thumbUrl: "/w/ch/api/attachments/img-1/file",
      filename: "photo.png",
      durationMs: undefined,
    })
    expect(gallery[1]).toEqual({
      id: "vid-1",
      kind: "video",
      url: "/w/ch/api/attachments/vid-1/file",
      thumbUrl: "/w/ch/api/attachments/vid-1/file?variant=thumb",
      filename: "clip1.mp4",
      durationMs: 8500,
    })
  })

  test("toMediaGalleryItem falls back to thumb_url only for images", () => {
    expect(
      toMediaGalleryItem({
        id: "img-thumb-only",
        file_id: "f1",
        kind: "image",
        status: "ready",
        filename: "",
        content_type: "image/jpeg",
        size: 100,
        thumb_url: "/thumb.jpg",
      }),
    ).toEqual({
      id: "img-thumb-only",
      kind: "image",
      url: "/thumb.jpg",
      thumbUrl: "/thumb.jpg",
      filename: "image.jpg",
      durationMs: undefined,
    })

    expect(
      toMediaGalleryItem({
        id: "vid-thumb-only",
        file_id: "f2",
        kind: "video",
        status: "ready",
        filename: "a.mp4",
        content_type: "video/mp4",
        size: 100,
        thumb_url: "/poster.jpg",
      }),
    ).toBeNull()
  })
})
