package contact

import (
	"context"

	"github.com/cockroachdb/errors"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/channel"
)

// SummaryDTO 是联系人模块的概览：当前成员可见的各关系域与认证态联系人数量、可见渠道列表、活跃语言列表及已保存筛选视图。
type SummaryDTO struct {
	All        int64             `json:"all" doc:"当前成员可见的全部联系人总数"`
	Customers  int64             `json:"customers" doc:"客户关系域联系人总数（含已认证客户与客户线索）"`
	Users      int64             `json:"users" doc:"已认证客户数量（含 customer 关系且绑定 external_user_id）"`
	Leads      int64             `json:"leads" doc:"客户线索数量（含 customer 关系且未绑定 external_user_id）"`
	Partners   int64             `json:"partners" doc:"商务联系人数量（含 partner 关系）"`
	MyPartners int64             `json:"my_partners" doc:"归属于当前成员的商务联系人数量"`
	Internal   int64             `json:"internal" doc:"内部联系人数量（含 internal 关系）"`
	Channels   []channel.Summary `json:"channels" doc:"当前成员可见的渠道，供联系人列表按渠道筛选"`
	Languages  []string          `json:"languages" nullable:"false" doc:"当前成员可见联系人中实际出现过的语言标签（BCP 47），按使用人数降序排列"`
	Views      []ViewSummary     `json:"views" doc:"当前成员可见的联系人已保存筛选视图及实时数量"`
}

// SummaryOutput 是联系人概览的响应。
type SummaryOutput struct {
	Body SummaryDTO
}

// GetSummary 读取工作区联系人的各关系域数量和渠道列表。
type GetSummary struct {
	db *bun.DB
}

// NewGetSummary 返回读取联系人概览的动作。
func NewGetSummary(db *bun.DB) *GetSummary { return &GetSummary{db: db} }

// Handle 返回 sub 所在工作区中 sub 能看到的各关系域/认证态数量，以及可见渠道概要列表。
func (a *GetSummary) Handle(ctx context.Context, sub identity.Subject) (*SummaryDTO, error) {
	var counts struct {
		All        int64 `bun:"all_cnt"`
		Customers  int64 `bun:"customers_cnt"`
		Users      int64 `bun:"users_cnt"`
		Leads      int64 `bun:"leads_cnt"`
		Partners   int64 `bun:"partners_cnt"`
		MyPartners int64 `bun:"my_partners_cnt"`
		Internal   int64 `bun:"internal_cnt"`
	}
	q := visible(
		a.db.NewSelect().TableExpr("contacts AS contact").
			ColumnExpr("count(*) AS all_cnt").
			ColumnExpr("count(*) FILTER (WHERE ? = ANY(contact.audiences)) AS customers_cnt", string(channel.AudienceCustomer)).
			ColumnExpr("count(*) FILTER (WHERE ? = ANY(contact.audiences) AND contact.external_user_id <> '') AS users_cnt", string(channel.AudienceCustomer)).
			ColumnExpr("count(*) FILTER (WHERE ? = ANY(contact.audiences) AND contact.external_user_id = '') AS leads_cnt", string(channel.AudienceCustomer)).
			ColumnExpr("count(*) FILTER (WHERE ? = ANY(contact.audiences)) AS partners_cnt", string(channel.AudiencePartner)).
			ColumnExpr("count(*) FILTER (WHERE ? = ANY(contact.audiences)) AS internal_cnt", string(channel.AudienceInternal)).
			Where("contact.tenant_id = ?", sub.Tenant),
		sub,
	)
	if sub.Type == memberActor && sub.ID != "" {
		q = q.ColumnExpr(
			"count(*) FILTER (WHERE ? = ANY(contact.audiences) AND EXISTS (SELECT 1 FROM contact_owners co WHERE co.tenant_id = contact.tenant_id AND co.contact_id = contact.id AND co.member_id = ?)) AS my_partners_cnt",
			string(channel.AudiencePartner), sub.ID,
		)
	} else {
		q = q.ColumnExpr("0::bigint AS my_partners_cnt")
	}
	err := q.Scan(ctx, &counts)
	if err != nil {
		return nil, errors.Wrap(err, "count contacts by audience")
	}
	out := SummaryDTO{
		All:        counts.All,
		Customers:  counts.Customers,
		Users:      counts.Users,
		Leads:      counts.Leads,
		Partners:   counts.Partners,
		MyPartners: counts.MyPartners,
		Internal:   counts.Internal,
		Channels:   []channel.Summary{},
		Languages:  []string{},
		Views:      []ViewSummary{},
	}
	var chRows []channel.Channel
	if err := visibleChannels(
		a.db.NewSelect().Model(&chRows).Where("channel.tenant_id = ?", sub.Tenant),
		sub,
	).OrderExpr("channel.name ASC, channel.id ASC").Scan(ctx); err != nil {
		return nil, errors.Wrap(err, "list channels for contacts")
	}
	for i := range chRows {
		out.Channels = append(out.Channels, chRows[i].Summary())
	}

	var langRows []struct {
		Language string `bun:"language"`
		Count    int64  `bun:"cnt"`
	}
	if err := visible(
		a.db.NewSelect().TableExpr("contacts AS contact").
			Column("contact.language").ColumnExpr("count(*) AS cnt").
			Where("contact.tenant_id = ? AND contact.language <> ''", sub.Tenant),
		sub,
	).Group("contact.language").OrderExpr("cnt DESC, contact.language ASC").Scan(ctx, &langRows); err != nil {
		return nil, errors.Wrap(err, "list languages for contacts")
	}
	for _, r := range langRows {
		out.Languages = append(out.Languages, r.Language)
	}

	viewGroup := NewViews(a.db)
	savedViews, err := viewGroup.List(ctx, sub, "")
	if err != nil {
		return nil, errors.Wrap(err, "list contact views for summary")
	}
	for _, v := range savedViews {
		cfg := normalizeViewConfig(v.Config)
		n, err := applyFilter(
			visible(a.db.NewSelect().TableExpr("contacts AS contact").Where("contact.tenant_id = ?", sub.Tenant), sub),
			cfg.Filter, sub,
		).Count(ctx)
		if err != nil {
			return nil, errors.Wrap(err, "count contacts for view")
		}
		out.Views = append(out.Views, ViewSummary{
			ID:       v.ID,
			Scope:    v.Scope,
			Name:     v.Name,
			Config:   cfg,
			Position: v.Position,
			Editable: viewGroup.CanManage(sub, v),
			Count:    int64(n),
		})
	}
	return &out, nil
}

// HTTP 处理 GET /t/{slug}/api/contacts/summary。
func (a *GetSummary) HTTP(ctx context.Context, _ *struct{}) (*SummaryOutput, error) {
	sub, _ := identity.FromContext(ctx)
	s, err := a.Handle(ctx, sub)
	if err != nil {
		return nil, err
	}
	return &SummaryOutput{Body: *s}, nil
}
