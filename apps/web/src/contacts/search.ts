import type { ChannelAudience, ContactSort } from "@agents-desk/client/tenant"

/** ContactsSearch 是联系人列表页的地址参数，支持按视图、关系域、强认证状态、归属成员、关键词、语言、渠道、标签筛选与排序。 */
export interface ContactsSearch {
  view?: string
  audience?: ChannelAudience
  verified?: "true" | "false"
  owner?: string
  q?: string
  language?: string
  channel?: string
  tag?: string
  sort: ContactSort
}

/** validateContactsSearch 解析并规范化联系人列表页的地址参数，无效的取值回退到默认值。 */
export function validateContactsSearch(raw: Record<string, unknown>): ContactsSearch {
  const view = typeof raw.view === "string" && raw.view.trim() ? raw.view.trim() : undefined
  const audience =
    raw.audience === "customer" || raw.audience === "partner" || raw.audience === "internal" ? raw.audience : undefined
  const verified = raw.verified === "true" || raw.verified === "false" ? raw.verified : undefined
  const owner = typeof raw.owner === "string" && raw.owner.trim() ? raw.owner.trim() : undefined
  const q = typeof raw.q === "string" && raw.q.trim() ? raw.q : undefined
  const language = typeof raw.language === "string" && raw.language.trim() ? raw.language : undefined
  const channel = typeof raw.channel === "string" && raw.channel.trim() ? raw.channel : undefined
  const tag = typeof raw.tag === "string" && raw.tag.trim() ? raw.tag : undefined
  const sort: ContactSort = raw.sort === "created" ? "created" : "recent"
  return { view, audience, verified, owner, q, language, channel, tag, sort }
}
