package conversation

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/cockroachdb/errors"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
)

// TimelineInput 是读取时间线的请求：从序号 after 之后读、before 之前读更早历史，或者以 around 为中心读取前后一段，最多 limit 项。
type TimelineInput struct {
	ID     string `path:"id" format:"uuid"`
	After  int64  `query:"after" minimum:"0" doc:"只读取序号大于它的项；收到推送后用它增量读取"`
	Before string `query:"before" doc:"只读取序号小于它的更早历史项（支持 0 和负数回填序号）"`
	Around int64  `query:"around" minimum:"0" doc:"以这个序号为中心读取前后一段，用于从搜索结果定位较早的消息"`
	Limit  int    `query:"limit" minimum:"1" maximum:"500" default:"100"`
}

// TimelineOutput 是时间线中的一段，按序号从小到大。
type TimelineOutput struct {
	Body []ItemDTO
}

// Timeline 读取会话的时间线。
type Timeline struct {
	db       *bun.DB
	media    Media
	registry channel.Registry
}

// NewTimeline 返回读取时间线的动作；media 用于填充消息附带的附件地址（测试中不涉及附件时可省略）。
func NewTimeline(db *bun.DB, media ...Media) *Timeline {
	var m Media
	if len(media) > 0 {
		m = media[0]
	}
	return &Timeline{db: db, media: m, registry: channel.DefaultRegistry()}
}

// WithRegistry 注入渠道连接器注册表，用于计算每条时间线项的编辑与删除能力。
func (a *Timeline) WithRegistry(registry channel.Registry) *Timeline {
	if registry != nil {
		a.registry = registry
	}
	return a
}

// Handle 返回 sub 所在工作区中会话 id 的时间线项，最多 limit 项，按序号从小到大：
// after 为 0 时返回最新的 limit 项，after 大于 0 时返回序号大于 after 的项。
// 成员能看到全部的项，包括内部备注；对方发来、还缺 sub 的语言的译文的消息标为 Untranslated。会话不存在或 sub 看不到时返回 ErrNotFound。
func (a *Timeline) Handle(ctx context.Context, sub identity.Subject, id string, after int64, limit int) ([]ItemDTO, error) {
	return a.list(ctx, sub, id, after, nil, limit, after == 0)
}

// HandleBefore 返回 sub 所在工作区中会话 id 序号严格小于 before 的最多 limit 项，按序号从小到大排列。
func (a *Timeline) HandleBefore(ctx context.Context, sub identity.Subject, id string, before int64, limit int) ([]ItemDTO, error) {
	return a.list(ctx, sub, id, 0, &before, limit, false)
}

// list 查询会话 id 的时间线项并转为 ItemDTO；
// before 非空时取 seq < *before 的最新 limit 项并反转为升序；latest 为 true 时取最新 limit 项并反转为升序；否则取 seq > after 的升序项。
func (a *Timeline) list(ctx context.Context, sub identity.Subject, id string, after int64, before *int64, limit int, latest bool) ([]ItemDTO, error) {
	if err := authorize(sub, auth.ConversationsRead); err != nil {
		return nil, err
	}
	c, err := findVisible(ctx, a.db, sub, id, false)
	if err != nil {
		return nil, err
	}
	var items []Item
	q := a.db.NewSelect().Model(&items).
		Where("item.conversation_id = ?", id).
		Where("NOT EXISTS (SELECT 1 FROM message_deletions md WHERE md.item_id = item.id)")
	reverse := false
	switch {
	case before != nil:
		q = q.Where("item.seq < ?", *before).OrderExpr("item.seq DESC").Limit(int64(limit))
		reverse = true
	case latest:
		q = q.OrderExpr("item.seq DESC").Limit(int64(limit))
		reverse = true
	default:
		q = q.Where("item.seq > ?", after).OrderExpr("item.seq ASC").Limit(int64(limit))
	}
	if err := q.Scan(ctx); err != nil {
		return nil, errors.Wrap(err, "list timeline items")
	}
	if reverse {
		slices.Reverse(items)
	}
	mc, _, _, err := loadConversationMutationContext(ctx, a.db, a.registry, sub, c, items)
	if err != nil {
		return nil, err
	}
	dtos, err := toItemDTOsWithContext(ctx, a.db, a.media, items, mc)
	if err != nil {
		return nil, err
	}
	language, err := MemberLanguage(ctx, a.db, sub)
	if err != nil {
		return nil, err
	}
	markUntranslated(dtos, sub.ID, language)
	return dtos, nil
}

// HTTP 处理 GET /t/{slug}/api/conversations/{id}/items。
func (a *Timeline) HTTP(ctx context.Context, in *TimelineInput) (*TimelineOutput, error) {
	sub, _ := identity.FromContext(ctx)
	var before *int64
	if raw := strings.TrimSpace(in.Before); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil, ErrInvalidBefore.New()
		}
		before = &v
	}
	after := in.After
	if before == nil && in.Around > 0 {
		half := int64(in.Limit) / 2
		if in.Around > half {
			after = in.Around - half - 1
		} else {
			after = 0
		}
	}
	latest := before == nil && in.Around == 0 && in.After == 0
	items, err := a.list(ctx, sub, in.ID, after, before, in.Limit, latest)
	if err != nil {
		return nil, err
	}
	return &TimelineOutput{Body: items}, nil
}
