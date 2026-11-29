package contact

import (
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/channel"
	"agents-desk/internal/lang"
)

// Filter 是联系人列表、保存的筛选视图和联系人导出共用的正交筛选条件。
type Filter struct {
	Audience       channel.Audience `json:"audience,omitempty" doc:"按关系域筛选：customer、partner 或 internal；为空表示全部可见联系人"`
	Verified       *bool            `json:"verified,omitempty" doc:"按强身份认证状态筛选：true 仅已认证客户，false 仅未认证联系人；为空不限"`
	Q              string           `json:"q,omitempty" maxLength:"100" doc:"按名字、邮箱、外部用户编号或工作区内编号（如 #128）搜索"`
	Language       string           `json:"language,omitempty" maxLength:"35" doc:"按客户的语言（BCP 47）筛选，传主语言时同时匹配带子标签的写法"`
	ChannelID      string           `json:"channel_id,omitempty" pattern:"^([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})?$" doc:"按渠道筛选"`
	TagID          string           `json:"tag_id,omitempty" pattern:"^([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})?$" doc:"按标签筛选"`
	OrganizationID string           `json:"organization_id,omitempty" pattern:"^([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})?$" doc:"按所属客户组织筛选"`
	OwnerMemberID  string           `json:"owner_member_id,omitempty" pattern:"^(|me|unassigned|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$" doc:"按归属成员筛选：成员 UUID、me（归属于我）或 unassigned（未分配归属）"`
}

// applyFilter 把筛选条件 f 叠加到联系人查询 q 上，q 中联系人表的别名是 contact。
// 未指定 Audience 与 Verified 时返回当前成员可见的全部联系人。
func applyFilter(q *bun.SelectQuery, f Filter, sub identity.Subject) *bun.SelectQuery {
	if f.Audience != "" {
		q = q.Where("? = ANY(contact.audiences)", string(f.Audience))
	}
	if f.Verified != nil {
		if *f.Verified {
			q = q.Where("contact.external_user_id <> ''")
		} else {
			q = q.Where("contact.external_user_id = ''")
		}
	}
	if kw := strings.TrimSpace(f.Q); kw != "" {
		like := "%" + database.EscapeLike(kw) + "%"
		num, hasNum := parseNumberQuery(kw)
		q = q.WhereGroup(" AND ", func(q *bun.SelectQuery) *bun.SelectQuery {
			q = q.Where(`contact.name ILIKE ? ESCAPE '\'`, like).
				WhereOr(`contact.email ILIKE ? ESCAPE '\'`, like).
				WhereOr(`contact.external_user_id ILIKE ? ESCAPE '\'`, like)
			if hasNum {
				q = q.WhereOr("contact.number = ?", num)
			}
			return q
		})
	}
	if l := strings.TrimSpace(f.Language); l != "" {
		if canonical, ok := lang.Canonical(l); ok {
			l = canonical
		}
		if !strings.Contains(l, "-") {
			q = q.Where("(contact.language = ? OR contact.language LIKE ?)", l, l+"-%")
		} else {
			q = q.Where("contact.language = ?", l)
		}
	}
	if f.ChannelID != "" {
		q = q.Where(
			"EXISTS (SELECT 1 FROM contact_identities ci WHERE ci.tenant_id = contact.tenant_id AND ci.contact_id = contact.id AND ci.channel_id = ?)",
			f.ChannelID,
		)
	}
	if f.TagID != "" {
		q = q.Where(
			"EXISTS (SELECT 1 FROM contact_tags ct WHERE ct.tenant_id = contact.tenant_id AND ct.contact_id = contact.id AND ct.tag_id = ?)",
			f.TagID,
		)
	}
	if f.OrganizationID != "" {
		q = q.Where("contact.organization_id = ?", f.OrganizationID)
	}
	if owner := strings.TrimSpace(f.OwnerMemberID); owner != "" {
		switch owner {
		case OwnerFilterMe:
			if sub.Type != memberActor || sub.ID == "" {
				q = q.Where("1 = 0")
			} else {
				q = q.Where(
					"EXISTS (SELECT 1 FROM contact_owners co WHERE co.tenant_id = contact.tenant_id AND co.contact_id = contact.id AND co.member_id = ?)",
					sub.ID,
				)
			}
		case OwnerFilterUnassigned:
			q = q.Where(
				"NOT EXISTS (SELECT 1 FROM contact_owners co WHERE co.tenant_id = contact.tenant_id AND co.contact_id = contact.id)",
			)
		default:
			if _, err := uuid.Parse(owner); err != nil {
				q = q.Where("1 = 0")
			} else {
				q = q.Where(
					"EXISTS (SELECT 1 FROM contact_owners co WHERE co.tenant_id = contact.tenant_id AND co.contact_id = contact.id AND co.member_id = ?)",
					owner,
				)
			}
		}
	}
	return q
}

// mergeFilter 把视图的默认筛选 base 与用户临时覆盖 override 合并（非空覆盖）。
func mergeFilter(base, override Filter) Filter {
	out := base
	if override.Audience != "" {
		out.Audience = override.Audience
	}
	if override.Verified != nil {
		v := *override.Verified
		out.Verified = &v
	}
	if strings.TrimSpace(override.Q) != "" {
		out.Q = override.Q
	}
	if strings.TrimSpace(override.Language) != "" {
		out.Language = override.Language
	}
	if override.ChannelID != "" {
		out.ChannelID = override.ChannelID
	}
	if override.TagID != "" {
		out.TagID = override.TagID
	}
	if override.OrganizationID != "" {
		out.OrganizationID = override.OrganizationID
	}
	if strings.TrimSpace(override.OwnerMemberID) != "" {
		out.OwnerMemberID = strings.TrimSpace(override.OwnerMemberID)
	}
	return out
}

// parseVerifiedQuery 解析查询参数 verified（"true" / "false"）为可选布尔指针。
func parseVerifiedQuery(raw string) *bool {
	switch strings.TrimSpace(raw) {
	case "true":
		v := true
		return &v
	case "false":
		v := false
		return &v
	default:
		return nil
	}
}
