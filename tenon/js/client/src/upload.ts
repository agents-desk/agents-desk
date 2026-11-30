// 上传：优先按客户端协议把文件直传到对象存储（小文件单次 PUT，大文件自动并发分片），
// 服务端磁盘不支持直传（如本地开发磁盘）且客户端提供 upload 回退时自动透明降级。

import { isApiErrorLike } from "./errors"
import { type AbortSignalLike, abortError, type BlobLike, type FetchLike, globalFetch } from "./fetch"

/** 对象存储的签名请求，与服务端 filesystem.SignedRequest 的 JSON 相同。 */
export interface SignedRequest {
  url: string
  method: string
  headers?: Record<string, readonly string[] | string>
}

/** 分片上传的会话，与服务端 filesystem.Multipart 的 JSON 相同：除最后一片外，每片正好 part_size 字节。 */
export interface Multipart {
  upload_id: string
  part_size: number
  part_count: number
}

/** 已经上传的一片，合并时交给服务端。 */
export interface UploadedPart {
  number: number
  etag: string
}

/**
 * 直传的各个步骤，适合自定义接口路径时手动装配：
 *
 *	{
 *	  prepare: (input) => api.file.prepare(input),
 *	  sign: (id) => api.file.signPut(id),
 *	  multipart: {
 *	    create: (id) => api.file.multipartCreate(id),
 *	    signPart: (id, uploadId, n) => api.file.multipartSignPart(id, uploadId, n),
 *	    complete: (id, uploadId, parts) => api.file.multipartComplete(id, uploadId, { parts }),
 *	    abort: (id, uploadId) => api.file.multipartAbort(id, uploadId),
 *	  },
 *	}
 */
export interface UploadSteps<F extends { id: string }> {
  /** 登记文件，返回 temporary 状态的文件。 */
  prepare(input: { filename: string; content_type?: string; size: number }): Promise<F>
  /** 为单次上传签名。 */
  sign(id: string): Promise<SignedRequest>
  /** 分片上传的步骤；不提供时总是单次上传。 */
  multipart?: {
    create(id: string): Promise<Multipart>
    signPart(id: string, uploadId: string, number: number): Promise<SignedRequest>
    complete(id: string, uploadId: string, parts: UploadedPart[]): Promise<F>
    abort(id: string, uploadId: string): Promise<unknown>
  }
}

/**
 * FileClient 是 fileapi.Register 生成的客户端 file 分组（例如 api.file）的形状：
 * 支持直传（prepare / signPut / multipart*）与可选的本地磁盘回退上传（upload）。
 */
export interface FileClient<F extends { id: string } = { id: string }, B extends BlobLike = BlobLike> {
  prepare(body: { filename: string; content_type?: string; size: number }): Promise<F>
  signPut(id: string): Promise<SignedRequest>
  multipartCreate(id: string): Promise<Multipart>
  multipartSignPart(id: string, uploadId: string, number: number): Promise<SignedRequest>
  multipartComplete(id: string, uploadId: string, body: { parts: UploadedPart[] }): Promise<F>
  multipartAbort(id: string, uploadId: string): Promise<unknown>
  upload?(form: { file: B }): Promise<F>
}

/** uploadFile 的选项。 */
export interface UploadOptions {
  /** 发送到对象存储的 fetch，默认是全局的 fetch。签名的地址已经带有凭据，不需要 Authorization。 */
  fetch?: FetchLike
  /** 取消上传：未完成的分片会话随之放弃。 */
  signal?: AbortSignalLike
  /** 进度：单次上传在完成时调用一次，分片上传每完成一片调用一次。 */
  onProgress?: (progress: { loaded: number; total: number }) => void
  /** 文件大于这个字节数时分片上传，默认 16 MiB（与服务端 minPartSize 一致）。 */
  multipartThreshold?: number
  /** 同时上传的分片数，默认 4。 */
  concurrency?: number
  /** 一片上传失败后重新签名并重传的次数，默认 2；仍然失败时放弃分片会话。 */
  partRetries?: number
}

/** 对象存储拒绝上传时抛出的错误。 */
export class UploadError extends Error {
  constructor(
    readonly status: number,
    readonly part?: number,
  ) {
    super(part === undefined ? `upload failed: HTTP ${status}` : `upload of part ${part} failed: HTTP ${status}`)
    this.name = "UploadError"
  }
}

/** 记录服务端磁盘不支持直传的 FileClient 实例，避免本地开发环境下每次上传重复探测。 */
const unsupportedDirectClients = new WeakSet<object>()

function isFileClient<F extends { id: string }, B extends BlobLike>(
  target: UploadSteps<F> | FileClient<F, B>,
): target is FileClient<F, B> {
  return "signPut" in target && typeof target.signPut === "function"
}

/**
 * 把 file 上传到文件存储，返回登记的 temporary 文件记录（交给业务接口确认后转为 ready）：
 * - 直接传入 fileapi.Register 生成的 api.file 客户端（FileClient）或自定义 UploadSteps；
 * - 小文件签名一次以单次 PUT 直传对象存储，大于 multipartThreshold（默认 16 MiB）自动并发分片上传；
 * - 传入带 upload 方法的 FileClient 且服务端返回 filesystem.direct_upload_unsupported（如本地磁盘）时，透明降级为服务端上传。
 */
export async function uploadFile<F extends { id: string }, B extends BlobLike>(
  file: B,
  target: UploadSteps<F> | FileClient<F, B>,
  options: UploadOptions = {},
): Promise<F> {
  const send = options.fetch ?? globalFetch()
  const { signal } = options
  const total = file.size
  if (signal?.aborted) throw abortError()

  const client = isFileClient(target) ? target : undefined
  const steps: UploadSteps<F> = isFileClient(target)
    ? {
        prepare: (body) => target.prepare(body),
        sign: (id) => target.signPut(id),
        multipart: {
          create: (id) => target.multipartCreate(id),
          signPart: (id, uploadId, n) => target.multipartSignPart(id, uploadId, n),
          complete: (id, uploadId, parts) => target.multipartComplete(id, uploadId, { parts }),
          abort: (id, uploadId) => target.multipartAbort(id, uploadId),
        },
      }
    : target

  const fallbackUpload = async (): Promise<F> => {
    if (!client?.upload) throw new Error("upload: direct upload is not supported and no server fallback is configured")
    const record = await client.upload({ file })
    options.onProgress?.({ loaded: total, total })
    return record
  }

  if (client?.upload && unsupportedDirectClients.has(client)) {
    return await fallbackUpload()
  }

  let prepared: F
  try {
    prepared = await steps.prepare({
      filename: file.name ?? "file",
      content_type: file.type || undefined,
      size: total,
    })
  } catch (err) {
    if (client?.upload && isApiErrorLike(err) && err.code === "filesystem.direct_upload_unsupported") {
      unsupportedDirectClients.add(client)
      if (signal?.aborted) throw abortError()
      return await fallbackUpload()
    }
    throw err
  }
  if (signal?.aborted) throw abortError()

  const put = async (req: SignedRequest, body: unknown, part?: number) => {
    const res = await send(req.url, { method: req.method, headers: flatten(req.headers), body, signal })
    if (!res.ok) throw new UploadError(res.status, part)
    return res
  }

  if (!steps.multipart || total <= (options.multipartThreshold ?? 16 << 20)) {
    await put(await steps.sign(prepared.id), file)
    options.onProgress?.({ loaded: total, total })
    return prepared
  }

  const mp = steps.multipart
  const session = await mp.create(prepared.id)
  try {
    const parts: UploadedPart[] = []
    let loaded = 0
    let next = 1
    let failed = false
    const worker = async () => {
      while (next <= session.part_count && !failed) {
        if (signal?.aborted) throw abortError()
        const number = next++
        const start = (number - 1) * session.part_size
        const end = Math.min(start + session.part_size, total)
        let res: Awaited<ReturnType<typeof put>> | undefined
        for (let attempt = 0; !res; attempt++) {
          try {
            res = await put(await mp.signPart(prepared.id, session.upload_id, number), file.slice(start, end), number)
          } catch (err) {
            if (signal?.aborted || attempt >= (options.partRetries ?? 2)) throw err
          }
        }
        const etag = res.headers.get("ETag")
        if (!etag)
          throw new Error(
            "upload: the object storage did not expose the ETag header; allow it in the bucket CORS settings",
          )
        parts.push({ number, etag })
        loaded += end - start
        options.onProgress?.({ loaded, total })
      }
    }
    const run = () =>
      worker().catch((err) => {
        failed = true // 其他分片不再开始
        throw err
      })
    await Promise.all(Array.from({ length: Math.min(options.concurrency ?? 4, session.part_count) }, run))
    parts.sort((a, b) => a.number - b.number)
    return await mp.complete(prepared.id, session.upload_id, parts)
  } catch (err) {
    await mp.abort(prepared.id, session.upload_id).catch(() => {})
    throw err
  }
}

/** 把签名的请求头（值可能是数组）转为普通对象。 */
function flatten(headers: SignedRequest["headers"]): Record<string, string> {
  const out: Record<string, string> = {}
  for (const [k, v] of Object.entries(headers ?? {})) out[k] = Array.isArray(v) ? v.join(", ") : String(v)
  return out
}
