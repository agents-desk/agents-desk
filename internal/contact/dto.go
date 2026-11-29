package contact

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/channel"
	"agents-desk/internal/lang"
	"agents-desk/internal/organization"
)

// ContactDTO 是接口中的联系人概要信息，用于联系人列表和资料页。
type ContactDTO struct {
	ID                string                `json:"id"`
	Number            int64                 `json:"number" doc:"联系人在工作区内的递增编号，从 1 开始"`
	Audiences         []channel.Audience    `json:"audiences" nullable:"false" doc:"联系人的业务关系域集合（customer 客户、partner 商务、internal 内部员工）"`
	Verified          bool                  `json:"verified" doc:"是否已通过强身份认证（绑定了业务用户编号）"`
	MemberID          *string               `json:"member_id,omitempty" doc:"内部联系人关联的工作区成员 ID"`
	OrganizationID    *string               `json:"organization_id,omitempty" doc:"关联的客户公司/组织 ID"`
	Organization      *organization.Summary `json:"organization,omitempty" doc:"关联的客户公司/组织概要"`
	Name              string                `json:"name"`
	Company           string                `json:"company" doc:"联系人所属公司或组织名称"`
	Email             string                `json:"email"`
	ExternalUserID    string                `json:"external_user_id,omitempty" doc:"产品后端传来的用户编号；未强认证时为空"`
	Language          string                `json:"language" doc:"客户的语言（BCP 47），按最近几条消息识别或成员手动设置"`
	LanguageManual    bool                  `json:"language_manual" doc:"语言是成员手动设置的：收到的消息不再改它"`
	Location          string                `json:"location" doc:"所在地"`
	TimeZone          string                `json:"time_zone" doc:"IANA 时区名，用于显示对方的当地时间"`
	Referrer          string                `json:"referrer" doc:"首次访问的来源页面"`
	Notes             string                `json:"notes" doc:"成员填写的联系人备注，跨会话持久可见"`
	NotesLanguage     string                `json:"notes_language,omitempty" doc:"联系人备注识别出的源语言（BCP 47）"`
	NotesTranslated   string                `json:"notes_translated,omitempty" doc:"当前查看成员语言的联系人备注译文；同语言或暂无时为空"`
	NotesUntranslated bool                  `json:"notes_untranslated,omitempty" doc:"联系人备注对当前查看成员是否还缺译文"`
	Attributes        map[string]any        `json:"attributes" doc:"自定义属性"`
	Owners            []OwnerSummary        `json:"owners" nullable:"false" doc:"联系人的归属成员列表，主负责人排在首位"`
	ConversationCount int                   `json:"conversation_count" doc:"当前成员可见的该联系人会话数"`
	LastSeenAt        *time.Time            `json:"last_seen_at,omitempty" doc:"最近活跃或联系的时间"`
	BlockedAt         *time.Time            `json:"blocked_at,omitempty" doc:"拉黑时间；非空表示已拉黑"`
	BlockedReason     string                `json:"blocked_reason,omitempty" doc:"拉黑原因说明"`
	CreatedAt         time.Time             `json:"created_at"`
	UpdatedAt         time.Time             `json:"updated_at"`
}

// IdentityDTO 是联系人在某个渠道中的身份。
type IdentityDTO struct {
	Channel    channel.Summary `json:"channel" doc:"所属渠道"`
	ExternalID string          `json:"external_id" doc:"在该渠道中的外部编号"`
	Verified   bool            `json:"verified" doc:"该渠道身份是否经过强身份认证"`
	CreatedAt  time.Time       `json:"created_at"`
}

// ContactDetailDTO 是联系人资料页返回的完整信息，包含渠道身份列表。
type ContactDetailDTO struct {
	ContactDTO
	Identities []IdentityDTO `json:"identities" doc:"联系人在各个渠道中的身份"`
}

// ContactDetailOutput 是返回单个联系人资料的响应。
type ContactDetailOutput struct {
	Body ContactDetailDTO
}

// toDTOs 把一批联系人转换为接口中的形式，并一次查出每个联系人对 sub 可见的会话数（含服务型会话与外部商务聊天）。
func toDTOs(ctx context.Context, db bun.IDB, sub identity.Subject, rows []Contact) ([]ContactDTO, error) {
	out := make([]ContactDTO, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	ids := make([]string, len(rows))
	var orgIDs []string
	seenOrg := map[string]bool{}
	for i := range rows {
		ids[i] = rows[i].ID
		if rows[i].OrganizationID != nil && *rows[i].OrganizationID != "" && !seenOrg[*rows[i].OrganizationID] {
			seenOrg[*rows[i].OrganizationID] = true
			orgIDs = append(orgIDs, *rows[i].OrganizationID)
		}
	}
	orgs, err := organization.Summaries(ctx, db, sub.Tenant, orgIDs)
	if err != nil {
		return nil, err
	}
	ownersByContact, err := loadOwnersByContact(ctx, db, sub.Tenant, ids)
	if err != nil {
		return nil, err
	}
	var counts []struct {
		ContactID string `bun:"contact_id"`
		Count     int    `bun:"count"`
	}
	err = visibleConversations(
		db.NewSelect().TableExpr("conversations AS conv").
			Column("conv.contact_id").ColumnExpr("count(*) AS count").
			Where("conv.tenant_id = ? AND conv.kind IN ('service', 'chat') AND conv.spam_at IS NULL AND conv.contact_id IN (?)", sub.Tenant, bun.In(ids)),
		sub,
	).Group("conv.contact_id").Scan(ctx, &counts)
	if err != nil {
		return nil, errors.Wrap(err, "count contact conversations")
	}
	byID := make(map[string]int, len(counts))
	for _, r := range counts {
		byID[r.ContactID] = r.Count
	}
	viewerLang, err := memberLanguageOf(ctx, db, sub)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		c := &rows[i]
		attrs := c.Attributes
		if attrs == nil {
			attrs = map[string]any{}
		}
		notesLang, notesTr, notesUntranslated := resolveNotesTranslation(c.Notes, c.NotesDerived, viewerLang)
		var orgSummary *organization.Summary
		if c.OrganizationID != nil && *c.OrganizationID != "" {
			if s, ok := orgs[*c.OrganizationID]; ok {
				orgSummary = &s
			}
		}
		owners := ownersByContact[c.ID]
		if owners == nil {
			owners = []OwnerSummary{}
		}
		out[i] = ContactDTO{
			ID: c.ID, Number: c.Number, Audiences: normalizeAudiences(c.Audiences...), Verified: c.IsVerified(),
			MemberID: c.MemberID, OrganizationID: c.OrganizationID, Organization: orgSummary,
			Name: c.Name, Company: c.Company, Email: c.Email, ExternalUserID: c.ExternalUserID,
			Language: c.Language, LanguageManual: c.LanguageManual,
			Location: c.Location, TimeZone: c.TimeZone, Referrer: c.Referrer, Notes: c.Notes,
			NotesLanguage: notesLang, NotesTranslated: notesTr, NotesUntranslated: notesUntranslated,
			Attributes: attrs, Owners: owners, ConversationCount: byID[c.ID],
			LastSeenAt: c.LastSeenAt, BlockedAt: c.BlockedAt, BlockedReason: c.BlockedReason,
			CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt,
		}
	}
	return out, nil
}

// memberLanguageOf 返回成员 sub 的沟通语言；不是成员时返回空字符串。
func memberLanguageOf(ctx context.Context, db bun.IDB, sub identity.Subject) (string, error) {
	if sub.Type != "member" || sub.ID == "" {
		return "", nil
	}
	var l string
	err := db.NewSelect().Table("members").Column("language").Where("id = ?", sub.ID).Scan(ctx, &l)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return l, errors.Wrap(err, "load member language for contact dto")
}

// resolveNotesTranslation 从联系人备注派生字段中提取源语言、viewerLang 译文与是否缺译文标记。
func resolveNotesTranslation(notes string, derived map[string]any, viewerLang string) (source, translated string, untranslated bool) {
	if strings.TrimSpace(notes) == "" {
		return "", "", false
	}
	source, _ = derived["language"].(string)
	if viewerLang == "" || source == "und" {
		return source, "", false
	}
	if source != "" && lang.Same(source, viewerLang) {
		return source, "", false
	}
	if trMap, _ := derived["translations"].(map[string]any); len(trMap) > 0 {
		if v, ok := trMap[viewerLang].(string); ok && v != "" {
			return source, v, false
		}
		for k, raw := range trMap {
			if v, ok := raw.(string); ok && v != "" && lang.Same(k, viewerLang) {
				return source, v, false
			}
		}
	}
	return source, "", true
}

// loadDetail 读取 sub 所在工作区中联系人 c 的完整资料（含渠道身份和 sub 可见的会话数）。
func loadDetail(ctx context.Context, db bun.IDB, sub identity.Subject, c *Contact) (*ContactDetailDTO, error) {
	dtos, err := toDTOs(ctx, db, sub, []Contact{*c})
	if err != nil {
		return nil, err
	}
	var idRows []Identity
	if err := db.NewSelect().Model(&idRows).
		Where("tenant_id = ? AND contact_id = ?", sub.Tenant, c.ID).
		OrderExpr("created_at ASC, channel_id ASC").Scan(ctx); err != nil {
		return nil, errors.Wrap(err, "load contact identities")
	}
	channels := map[string]channel.Summary{}
	if len(idRows) > 0 {
		chIDs := make([]string, len(idRows))
		for i, id := range idRows {
			chIDs[i] = id.ChannelID
		}
		var chRows []channel.Channel
		if err := visibleChannels(
			db.NewSelect().Model(&chRows).Where("channel.tenant_id = ? AND channel.id IN (?)", sub.Tenant, bun.In(chIDs)),
			sub,
		).Scan(ctx); err != nil {
			return nil, errors.Wrap(err, "load identity channels")
		}
		for i := range chRows {
			channels[chRows[i].ID] = chRows[i].Summary()
		}
	}
	identities := make([]IdentityDTO, 0, len(idRows))
	for _, id := range idRows {
		ch, ok := channels[id.ChannelID]
		if !ok {
			continue
		}
		identities = append(identities, IdentityDTO{Channel: ch, ExternalID: id.ExternalID, Verified: id.Verified, CreatedAt: id.CreatedAt})
	}
	return &ContactDetailDTO{ContactDTO: dtos[0], Identities: identities}, nil
}
