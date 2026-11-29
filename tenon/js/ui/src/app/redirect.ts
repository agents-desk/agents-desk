// 登录后的回跳地址与登录页查询参数：回跳地址只接受同源的相对路径，防止开放重定向。

/** 登录页的查询参数：redirect 是登录后回跳地址，switch 为 true 时允许已登录用户停留以切换账号。 */
export interface LoginSearch {
  redirect?: string
  switch?: boolean
}

/** 解析登录页的查询参数，用作登录路由的 validateSearch。 */
export function loginSearch(search: Record<string, unknown>): LoginSearch {
  const rawSwitch = search.switch
  const switchAccount = rawSwitch === true || rawSwitch === "1" || rawSwitch === "true" || rawSwitch === 1
  return {
    redirect: typeof search.redirect === "string" ? search.redirect : undefined,
    ...(switchAccount ? { switch: true } : {}),
  }
}

/** 构造登录页地址（不含 basepath）：带上 redirect，switchAccount 为 true 时附带 switch=1。 */
export function loginUrl(loginPath: string, options?: { redirect?: string; switchAccount?: boolean }): string {
  const params = new URLSearchParams()
  if (options?.redirect) params.set("redirect", options.redirect)
  if (options?.switchAccount) params.set("switch", "1")
  const qs = params.toString()
  return qs ? `${loginPath}?${qs}` : loginPath
}

/**
 * 返回可以安全跳转的地址：redirect 是以单个 / 开头、解析后仍在同一来源的相对路径时返回它（路径、查询和片段），
 * 否则返回 fallback。
 */
export function safeRedirect(redirect: unknown, fallback = "/"): string {
  if (
    typeof redirect !== "string" ||
    !redirect.startsWith("/") ||
    redirect.startsWith("//") ||
    redirect.includes("\\")
  ) {
    return fallback
  }
  const base = "http://tenon.invalid"
  try {
    const url = new URL(redirect, base)
    if (url.origin !== base) return fallback
    return `${url.pathname}${url.search}${url.hash}`
  } catch {
    return fallback
  }
}
