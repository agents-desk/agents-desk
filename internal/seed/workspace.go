package seed

import (
	"context"
	"fmt"
	"io"

	"github.com/cockroachdb/errors"
	"github.com/go-tenon/tenon/v2/authz"
	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/login"
	"github.com/go-tenon/tenon/v2/savedview"
	"github.com/uptrace/bun"

	"agents-desk/internal/attribute"
	"agents-desk/internal/auth"
	"agents-desk/internal/conversation"
	"agents-desk/internal/macro"
	"agents-desk/internal/member"
	"agents-desk/internal/tag"
	"agents-desk/internal/team"
)

// seedTagsAndAttributes 在示例工作区中写入默认标签和自定义属性定义，已存在的跳过。
func seedTagsAndAttributes(ctx context.Context, out io.Writer, db *bun.DB, inDemo identity.Subject) error {
	createTag := tag.NewCreate(db)
	createdTags := 0
	for _, item := range []tag.Changes{
		{Name: "VIP", Color: tag.Yellow, Description: "高价值客户"},
		{Name: "退款", Color: tag.DeepOrange, Description: "退款与取消订单相关"},
		{Name: "Bug", Color: tag.Red, Description: "产品故障或登录异常"},
		{Name: "待跟进", Color: tag.SkyBlue, Description: "需要后续跟进"},
	} {
		_, err := createTag.Handle(ctx, inDemo, item)
		switch {
		case errors.Is(err, tag.ErrNameTaken):
		case err != nil:
			return err
		default:
			createdTags++
		}
	}
	if createdTags > 0 {
		fmt.Fprintln(out, "已在示例工作区中创建", createdTags, "个示例标签")
	} else {
		fmt.Fprintln(out, "示例工作区已有示例标签，跳过")
	}

	createAttr := attribute.NewCreate(db)
	createdAttrs := 0
	for _, item := range []attribute.CreateParams{
		{
			Target: attribute.TargetConversation, Key: "issue_type", Name: "问题类型",
			Description: "用于分类咨询和后续统计", Type: attribute.TypeSelect,
			Options: []string{"物流", "退款", "账号", "支付", "优惠券"},
		},
		{
			Target: attribute.TargetConversation, Key: "order_no", Name: "订单号",
			Description: "关联的业务订单编号", Type: attribute.TypeText,
		},
		{
			Target: attribute.TargetContact, Key: "plan", Name: "套餐",
			Description: "客户当前的会员等级", Type: attribute.TypeSelect,
			Options: []string{"免费版", "专业版", "企业版"},
		},
		{
			Target: attribute.TargetContact, Key: "is_vip", Name: "VIP 客户",
			Description: "优先接待标记", Type: attribute.TypeBoolean,
		},
	} {
		_, err := createAttr.Handle(ctx, inDemo, item)
		switch {
		case errors.Is(err, attribute.ErrKeyTaken):
		case err != nil:
			return err
		default:
			createdAttrs++
		}
	}
	if createdAttrs > 0 {
		fmt.Fprintln(out, "已在示例工作区中创建", createdAttrs, "个示例属性")
	} else {
		fmt.Fprintln(out, "示例工作区已有示例属性，跳过")
	}
	return nil
}

// seedTeamMembers 把管理员 manager@ 和坐席 agent@ 加入示例工作区的团队收件箱 teamID。
func seedTeamMembers(ctx context.Context, out io.Writer, db *bun.DB, roles *authz.Store, memberLogins *login.Realm, files *filesystem.Service, inDemo identity.Subject, teamID string) error {
	put := team.NewPutMember(db, roles, memberLogins, files)
	for _, email := range []string{"manager@example.com", "agent@example.com"} {
		ref, err := memberLogins.Lookup(ctx, login.Email(email))
		if err != nil {
			return err
		}
		if _, err := put.Handle(ctx, inDemo, teamID, ref.ID); err != nil {
			return err
		}
	}
	fmt.Fprintln(out, "已在示例工作区中创建团队收件箱 一线客服：成员 manager@example.com、agent@example.com")
	return nil
}

// seedMacros 在示例工作区中写入共享和个人示例快捷回复，已存在相同快捷码的跳过。
func seedMacros(ctx context.Context, out io.Writer, db *bun.DB, roles *authz.Store, memberLogins *login.Realm, inDemo identity.Subject) error {
	create := macro.NewCreate(db, roles)
	high := conversation.High
	tomorrow := macro.SnoozeTomorrow

	// 查出常用标签，用于附带操作示例
	var tagRows []struct {
		ID   string `bun:"id"`
		Name string `bun:"name"`
	}
	if err := db.NewSelect().Table("tags").Column("id", "name").Where("tenant_id = ?", inDemo.Tenant).Scan(ctx, &tagRows); err != nil {
		return errors.Wrap(err, "load seed tags for macros")
	}
	tagsByName := map[string]string{}
	for _, row := range tagRows {
		tagsByName[row.Name] = row.ID
	}

	resolvedActions := macro.Actions{
		Status: &macro.StatusAction{Kind: conversation.StatusActionClose},
	}
	orderActions := macro.Actions{
		Priority:      &high,
		SetAttributes: map[string]any{"issue_type": "退款"},
	}
	if tid := tagsByName["退款"]; tid != "" {
		orderActions.AddTagIDs = []string{tid}
	}

	shared := []macro.CreateParams{
		{
			Scope:    macro.ScopeShared,
			Shortcut: "greeting",
			Title:    "欢迎语",
			Body:     "您好 {{contact.name | 朋友}}，我是客服 {{member.name}}，请问有什么可以帮您？",
		},
		{
			Scope:    macro.ScopeShared,
			Shortcut: "order",
			Title:    "核对订单与退款",
			Body:     "您好 {{contact.name | 朋友}}，我来为您优先核实订单进度。请确认您的联系邮箱是否为 {{contact.email | 您下单时填写的邮箱}}，并告知订单号。",
			Actions:  orderActions,
		},
		{
			Scope:    macro.ScopeShared,
			Shortcut: "resolved",
			Title:    "问题已解决并关闭",
			Body:     "很高兴为您解决问题，{{contact.name | 朋友}}！如后续还有需要，随时联系我们。",
			Actions:  resolvedActions,
		},
	}

	created := 0
	for _, p := range shared {
		_, err := create.Handle(ctx, inDemo, p)
		switch {
		case errors.Is(err, macro.ErrShortcutTaken):
		case err != nil:
			return err
		default:
			created++
		}
	}

	agentRef, err := memberLogins.Lookup(ctx, login.Email("agent@example.com"))
	if err != nil {
		return err
	}
	agentSub := identity.Subject{Type: member.Type, ID: agentRef.ID, Tenant: inDemo.Tenant}
	_, err = create.Handle(ctx, agentSub, macro.CreateParams{
		Scope:    macro.ScopePersonal,
		Shortcut: "tomorrow",
		Title:    "明日跟进提醒",
		Body:     "您好 {{contact.name | 朋友}}，这边已记录您的问题，将在明天为您同步最新进展。",
		Actions: macro.Actions{
			Assignee: &conversation.AssigneeChange{Mode: conversation.AssigneeMe},
			Status:   &macro.StatusAction{Kind: conversation.StatusActionSnooze, Snooze: &tomorrow},
		},
	})
	switch {
	case errors.Is(err, macro.ErrShortcutTaken):
	case err != nil:
		return err
	default:
		created++
	}

	if created > 0 {
		fmt.Fprintf(out, "已在示例工作区中创建 %d 条示例快捷回复\n", created)
	} else {
		fmt.Fprintln(out, "示例工作区已有示例快捷回复，跳过")
	}
	return nil
}

// seedViews 在示例工作区中写入共享和个人示例视图，已存在同名视图的跳过。
func seedViews(ctx context.Context, out io.Writer, db *bun.DB, memberLogins *login.Realm, inDemo identity.Subject, down conversation.Downstream) error {
	create := conversation.NewCreateView(db, down)
	waiting := true
	shared := []conversation.ViewCreateParams{
		{
			Scope: savedview.ScopeShared,
			Name:  "待回复会话",
			Config: conversation.ViewConfig{
				Filter: conversation.Filter{
					Statuses: []conversation.Status{conversation.Open},
					Waiting:  &waiting,
				},
				Sort: conversation.ByWaiting,
			},
		},
		{
			Scope: savedview.ScopeShared,
			Name:  "退款咨询",
			Config: conversation.ViewConfig{
				Filter: conversation.Filter{
					Statuses: []conversation.Status{conversation.Open},
					Attributes: []conversation.AttributeFilter{
						{Key: "issue_type", Op: conversation.AttrOpEq, Value: "退款"},
					},
				},
				Sort: conversation.ByWaiting,
			},
		},
	}

	created := 0
	for _, p := range shared {
		_, err := create.Handle(ctx, inDemo, p)
		switch {
		case errors.Is(err, savedview.ErrNameTaken):
		case err != nil:
			return err
		default:
			created++
		}
	}

	agentRef, err := memberLogins.Lookup(ctx, login.Email("agent@example.com"))
	if err != nil {
		return err
	}
	agentSub := identity.Subject{Type: member.Type, ID: agentRef.ID, Tenant: inDemo.Tenant, Permissions: []string{string(auth.ConversationsRead)}}
	_, err = create.Handle(ctx, agentSub, conversation.ViewCreateParams{
		Scope: savedview.ScopePersonal,
		Name:  "我负责的待回复",
		Config: conversation.ViewConfig{
			Filter: conversation.Filter{
				Statuses: []conversation.Status{conversation.Open},
				Assignee: &conversation.AssigneeFilter{Mode: conversation.AssigneeFilterMe},
				Waiting:  &waiting,
			},
			Sort: conversation.ByWaiting,
		},
	})
	switch {
	case errors.Is(err, savedview.ErrNameTaken):
	case err != nil:
		return err
	default:
		created++
	}

	if created > 0 {
		fmt.Fprintf(out, "已在示例工作区中创建 %d 个示例视图\n", created)
	} else {
		fmt.Fprintln(out, "示例工作区已有示例视图，跳过")
	}
	return nil
}
