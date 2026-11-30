package seed

import (
	"context"
	"fmt"
	"io"

	"github.com/cockroachdb/errors"
	"github.com/go-tenon/tenon/v2/authz"
	"github.com/go-tenon/tenon/v2/crypt"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/login"
	"github.com/uptrace/bun"

	"agents-desk/internal/auth"
	"agents-desk/internal/business"
	"agents-desk/internal/channel"
	"agents-desk/internal/contact"
	"agents-desk/internal/conversation"
	"agents-desk/internal/member"
	"agents-desk/internal/tenant"
	"agents-desk/internal/widget"
)

// seedBusinessDemo 为示例工作区配置商务策略、主管理员商务名片资料、两条完整配置的网页商务链接（公开短链 + VIP 口令专线）
// 与两条跨语言外部商务对话（幂等），开箱演示商务沟通工作台、访客留资/口令门禁、自动拉协作成员与自动打标签。
func seedBusinessDemo(ctx context.Context, out io.Writer, db *bun.DB, memberLogins *login.Realm, inDemo identity.Subject, addr tenant.Addresses, channels channel.Registry, down conversation.Downstream) error {
	exists, err := db.NewSelect().Model((*channel.Channel)(nil)).
		Where("tenant_id = ? AND kind = ?", inDemo.Tenant, channel.BusinessLink).Exists(ctx)
	if err != nil {
		return errors.Wrap(err, "check seed business links")
	}
	if exists {
		fmt.Fprintln(out, "示例工作区已有示例商务沟通数据，跳过")
		return nil
	}
	ownerRef, err := memberLogins.Lookup(ctx, login.Email("owner@example.com"))
	if err != nil {
		return err
	}
	managerRef, err := memberLogins.Lookup(ctx, login.Email("manager@example.com"))
	if err != nil {
		return err
	}
	subOwner := identity.Subject{Type: member.Type, ID: ownerRef.ID, Tenant: inDemo.Tenant, Permissions: auth.WithBase(auth.Owner.Permissions)}

	// 1. 设置工作区商务默认策略与主管理员商务名片资料
	policyGroup := business.NewPolicyGroup(db)
	if _, err := business.NewPolicyActions(db, policyGroup, nil, nil).Save(ctx, subOwner, business.Policy{
		LinksEnabled:                 true,
		TelegramAccountsEnabled:      true,
		MaxLinksPerMember:            10,
		MaxTelegramAccountsPerMember: 5,
		DefaultRequireIntake:         true,
		DefaultCompanyName:           "agents-desk Global",
		DefaultTranslationTone:       "formal",
	}); err != nil {
		return err
	}
	if _, err := db.NewUpdate().Table("members").
		Set("title = ?", "联合创始人 · 全球渠道合作").
		Set("bio = ?", "专注跨境支付与全球渠道代理合作，支持中英双语实时沟通，欢迎直接联系。").
		Where("id = ?", ownerRef.ID).Exec(ctx); err != nil {
		return errors.Wrap(err, "set seed owner business profile")
	}

	var vipTagID string
	_ = db.NewRaw("SELECT id FROM tags WHERE tenant_id = ? AND name = 'VIP'", inDemo.Tenant).Scan(ctx, &vipTagID)
	var defaultTagIDs []string
	if vipTagID != "" {
		defaultTagIDs = []string{vipTagID}
	}

	createLink := widget.NewCreateBusinessLink(db, addr.PublicURL)
	updateLink := widget.NewUpdateBusinessLink(db, addr.PublicURL)

	// 2. 链接一：公开短链 /c/owner-bd（带多语言名片、开场留资、快捷话题、自动协作成员与自动 VIP 标签）
	link1Loc := widget.Localization{
		DefaultLanguage: "zh-CN",
		Translations: map[string]widget.LocalizedCopy{
			"zh-CN": {
				Title:       "全球渠道合作专线",
				Greeting:    "您好！欢迎直接联系我沟通区域代理、阶梯批发报价或企业 API 对接事宜。",
				AwayMessage: "当前正在会议中，请留言您的公司名称与合作意向，我将在 2 小时内回复。",
				Starters: []string{
					"区域代理合作政策咨询",
					"500+ 台阶梯批发报价",
					"企业 API 集成对接支持",
				},
			},
			"en": {
				Title:       "Global Partnership Desk",
				Greeting:    "Hi! Reach out directly for regional distribution, volume wholesale pricing, or enterprise API integration.",
				AwayMessage: "Currently in a meeting. Please leave your company and inquiry — I'll reply within 2 hours.",
				Starters: []string{
					"Regional distributor policy",
					"Wholesale pricing for 500+ units",
					"Enterprise API integration support",
				},
			},
			"hi-Latn": {
				Title:       "Global Partnership Desk",
				Greeting:    "Namaste! Regional distribution, bulk wholesale pricing ya enterprise API integration ke liye seedha message karein.",
				AwayMessage: "Abhi meeting mein hoon. Apni company ka naam aur requirement chhod dein, main 2 ghante mein reply karunga.",
				Starters: []string{
					"Regional distributor policy",
					"500+ units ke liye wholesale pricing",
					"Enterprise API integration support",
				},
			},
		},
	}
	link1, err := createLink.Handle(ctx, subOwner, widget.CreateBusinessLinkBody{
		Name:         "全球渠道合作专线",
		Appearance:   widget.Appearance{Color: "#228be6"},
		Localization: &link1Loc,
	})
	if err != nil {
		return err
	}
	link1, err = updateLink.Handle(ctx, subOwner, link1.ID, widget.UpdateBusinessLinkBody{
		Name:         "全球渠道合作专线",
		PublicCode:   "owner-bd",
		Enabled:      true,
		Appearance:   widget.Appearance{Color: "#228be6"},
		Localization: &link1Loc,
		Card:         &widget.BusinessCardConfig{ShowOwner: true},
		Intake: &widget.BusinessIntakeConfig{
			Enabled: true,
			Name:    widget.IntakeRequired,
			Company: widget.IntakeOptional,
			Email:   widget.IntakeOptional,
			Note:    widget.IntakeOptional,
		},
		Business: &channel.BusinessPolicy{
			DefaultCollaboratorIDs: []string{managerRef.ID},
			DefaultTagIDs:          defaultTagIDs,
			TranslationTone:        "formal",
		},
	})
	if err != nil {
		return err
	}

	// 3. 链接二：口令保护专线 /c/vip-partner（口令 202688），方便直接演示口令门禁
	link2Loc := widget.Localization{
		DefaultLanguage: "zh-CN",
		Translations: map[string]widget.LocalizedCopy{
			"zh-CN": {
				Title:       "VIP 战略合作加密专线",
				Greeting:    "欢迎进入 VIP 战略合作专属通道，已为您接入优先响应团队。",
				OwnerTitle:  "战略大客户总监",
				AwayMessage: "专属顾问暂离，您的消息已标记最高优先级，稍后第一时间回复。",
				Starters: []string{
					"年度框架协议与定制 SLA",
					"专属大客户结算通道申请",
				},
			},
			"en": {
				Title:       "VIP Strategic Partner Line",
				Greeting:    "Welcome to our private VIP partner channel. You are connected to our priority response team.",
				OwnerTitle:  "Strategic Key Account Director",
				AwayMessage: "Your dedicated advisor is briefly away. Your message is marked highest priority.",
				Starters: []string{
					"Annual framework agreement & custom SLA",
					"Dedicated key account billing setup",
				},
			},
		},
	}
	link2, err := createLink.Handle(ctx, subOwner, widget.CreateBusinessLinkBody{
		Name:         "VIP 战略合作加密专线",
		Appearance:   widget.Appearance{Color: "#7950f2"},
		Localization: &link2Loc,
	})
	if err != nil {
		return err
	}
	link2, err = updateLink.Handle(ctx, subOwner, link2.ID, widget.UpdateBusinessLinkBody{
		Name:         "VIP 战略合作加密专线",
		PublicCode:   "vip-partner",
		Enabled:      true,
		Appearance:   widget.Appearance{Color: "#7950f2"},
		Localization: &link2Loc,
		Card:         &widget.BusinessCardConfig{ShowOwner: true},
		Intake: &widget.BusinessIntakeConfig{
			Enabled: true,
			Name:    widget.IntakeRequired,
			Company: widget.IntakeRequired,
			Email:   widget.IntakeOptional,
			Note:    widget.IntakeOff,
		},
		Access: &widget.BusinessAccessInput{
			Mode:     "passcode",
			Passcode: "202688",
		},
		Business: &channel.BusinessPolicy{
			DefaultCollaboratorIDs: []string{managerRef.ID},
			DefaultTagIDs:          defaultTagIDs,
			TranslationTone:        "formal",
		},
	})
	if err != nil {
		return err
	}

	receive := conversation.NewReceive(db, channels, down)
	sendMsg := conversation.NewSendChatMessage(db, down)

	// 4. 外部合作伙伴一：经公开短链发来英文批发询价（自动拉入管理员协作 + 自动打 VIP 标签）
	res1, err := receive.Handle(ctx, inDemo, conversation.ReceiveParams{
		ChannelID: link1.ID,
		From:      "b2b-vikram-1",
		FromName:  "Vikram Mehta",
		Text:      "Hi! We distribute mobile accessories across Mumbai and Pune. Could you share wholesale pricing for 500 units?",
	})
	if err != nil {
		return err
	}
	if _, err := db.NewUpdate().Table("conversations").Set("language = ?", "en").Where("id = ?", res1.ConversationID).Exec(ctx); err != nil {
		return errors.Wrap(err, "set seed business chat language")
	}
	if _, err := db.NewUpdate().Table("contacts").
		Set("email = ?", "vikram@indusparts.in").
		Set("company = ?", "IndusParts Retail Pvt. Ltd.").
		Where("id = (SELECT contact_id FROM conversations WHERE id = ?)", res1.ConversationID).Exec(ctx); err != nil {
		return errors.Wrap(err, "set seed business contact profile")
	}
	if _, err := sendMsg.Handle(ctx, subOwner, res1.ConversationID, conversation.SendChatMessageBody{
		Text: "你好 Vikram，欢迎合作！500 台的阶梯批发报价表我马上整理发给你，请问预计首单什么时候出货？",
	}); err != nil {
		return err
	}
	if _, err := sendMsg.Handle(ctx, subOwner, res1.ConversationID, conversation.SendChatMessageBody{
		Text:     "@管理员 这家印度渠道商体量不错，已自动拉你进聊，帮忙确认一下华南仓现货库存。",
		Note:     true,
		Mentions: []string{managerRef.ID},
	}); err != nil {
		return err
	}

	// 5. 外部合作伙伴二：经 VIP 加密专线发来欧洲企业定制咨询
	res2, err := receive.Handle(ctx, inDemo, conversation.ReceiveParams{
		ChannelID: link2.ID,
		From:      "b2b-elena-1",
		FromName:  "Elena Rostova",
		Text:      "Hello! We are evaluating an enterprise annual contract with dedicated EU settlement SLA. Can we schedule a call this week?",
	})
	if err != nil {
		return err
	}
	if _, err := db.NewUpdate().Table("conversations").Set("language = ?", "en").Where("id = ?", res2.ConversationID).Exec(ctx); err != nil {
		return errors.Wrap(err, "set seed vip business chat language")
	}
	if _, err := db.NewUpdate().Table("contacts").
		Set("email = ?", "elena@nordic-commerce.de").
		Set("company = ?", "Nordic Commerce GmbH").
		Where("id = (SELECT contact_id FROM conversations WHERE id = ?)", res2.ConversationID).Exec(ctx); err != nil {
		return errors.Wrap(err, "set seed vip business contact profile")
	}

	fmt.Fprintln(out, "已在示例工作区中创建 2 条示例商务沟通链接与商务对话：", link1.ChatURL, "、", link2.ChatURL)
	return nil
}

// seedWidget 在示例工作区中建聊天插件“官网”，新会话进入团队收件箱“一线客服”。示例工作区中已经有聊天插件时跳过。
func seedWidget(ctx context.Context, out io.Writer, db *bun.DB, keys *crypt.Crypt, inDemo identity.Subject) error {
	n, err := db.NewSelect().Model((*channel.Channel)(nil)).Where("tenant_id = ? AND kind = ?", inDemo.Tenant, channel.Widget).Count(ctx)
	if err != nil {
		return errors.Wrap(err, "count widgets")
	}
	if n > 0 {
		fmt.Fprintln(out, "示例工作区已有聊天插件，跳过")
		return nil
	}
	var teamID string
	if err := db.NewRaw("SELECT id FROM teams WHERE tenant_id = ? AND name = '一线客服'", inDemo.Tenant).Scan(ctx, &teamID); err != nil {
		return errors.Wrap(err, "find demo team")
	}
	widgetLoc := widget.Localization{
		DefaultLanguage: "zh-CN",
		Translations: map[string]widget.LocalizedCopy{
			"zh-CN":   {Title: "在线客服", Greeting: "你好！有什么可以帮你？"},
			"en":      {Title: "Support", Greeting: "Hi there! How can we help?"},
			"hi-Latn": {Title: "Support", Greeting: "Namaste! Hum aapki kya madad kar sakte hain?"},
		},
	}
	w, err := widget.NewCreate(db, keys).Handle(ctx, inDemo, widget.Changes{
		Name:         "官网",
		TeamID:       &teamID,
		Localization: &widgetLoc,
	})
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "已在示例工作区中创建聊天插件 官网：", w.ID)
	return nil
}

// seedOmnichannelDemo 在示例工作区中写入全渠道跨渠道会话演示数据（幂等）：
//   - 已跨渠道合流的 VIP 用户“陈晓明”：同时绑定“官网”聊天插件与“测试渠道”，同一条会话内先后经两个渠道收发消息；
//   - 一对待手动合并的跨渠道重复线索“林小雨（官网）”与“林小雨（外部渠道）”，各自有一条打开中的会话，方便演示一键合人与合窗。
func seedOmnichannelDemo(ctx context.Context, out io.Writer, db *bun.DB, roles *authz.Store, memberLogins *login.Realm, inDemo identity.Subject, channels channel.Registry, down conversation.Downstream) error {
	exists, err := db.NewSelect().Model((*contact.Contact)(nil)).
		Where("tenant_id = ? AND external_user_id = ?", inDemo.Tenant, "u-omni-1").Exists(ctx)
	if err != nil {
		return errors.Wrap(err, "check omnichannel demo contact")
	}
	if exists {
		fmt.Fprintln(out, "示例工作区已有跨渠道演示会话，跳过")
		return nil
	}
	var widgetCh, testCh channel.Channel
	if err := db.NewSelect().Model(&widgetCh).Where("tenant_id = ? AND kind = ?", inDemo.Tenant, channel.Widget).OrderExpr("created_at ASC").Limit(1).Scan(ctx); err != nil {
		return errors.Wrap(err, "find demo widget channel")
	}
	if err := db.NewSelect().Model(&testCh).Where("tenant_id = ? AND kind = ?", inDemo.Tenant, channel.Test).OrderExpr("created_at ASC").Limit(1).Scan(ctx); err != nil {
		return errors.Wrap(err, "find demo test channel")
	}
	ref, err := memberLogins.Lookup(ctx, login.Email("agent@example.com"))
	if err != nil {
		return err
	}
	agent, err := member.Resolve(db, roles)(identity.WithTenant(ctx, inDemo.Tenant), identity.Subject{Type: member.Type, ID: ref.ID})
	if err != nil {
		return err
	}
	receive, reply := conversation.NewReceive(db, channels, down), conversation.NewReply(db, down)

	// 1. 已认证跨渠道用户“陈晓明”：绑定官网插件 + 测试渠道，两条渠道的消息自动合流到同一条会话
	var alex *contact.Contact
	if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		alex, err = contact.ResolveUser(ctx, tx, inDemo.Tenant, widgetCh.ID, "widget-alex", "u-omni-1", contact.Profile{
			Name: "陈晓明", Email: "chen.xiaoming@example.com", TimeZone: "Asia/Shanghai", Referrer: "https://shop.example.com/orders/888",
		})
		if err != nil {
			return err
		}
		if _, err := contact.ResolveUser(ctx, tx, inDemo.Tenant, testCh.ID, "omni-alex", "u-omni-1", contact.Profile{
			Name: "陈晓明", Email: "chen.xiaoming@example.com",
		}); err != nil {
			return err
		}
		_, err = tx.NewUpdate().Model((*contact.Contact)(nil)).
			Set("location = ?", "上海").
			Set("notes = ?", "跨渠道 VIP 客户：同时在官网和外部渠道咨询订单进度").
			Where("id = ?", alex.ID).Exec(ctx)
		return err
	}); err != nil {
		return errors.Wrap(err, "seed omnichannel user")
	}

	r1, err := receive.Handle(ctx, inDemo, conversation.ReceiveParams{
		ChannelID: widgetCh.ID, From: "widget-alex", FromName: "陈晓明",
		Text: "你好，我刚在官网下的订单 ORD-20261126-888 支付成功了，但页面一直卡在确认中",
	})
	if err != nil {
		return err
	}
	if _, err := reply.Handle(ctx, agent, r1.ConversationID, conversation.ReplyBody{
		Text: "您好陈先生，我查到订单已入账，正在为您刷新物流单号，请稍等片刻。",
	}); err != nil {
		return err
	}
	// 同一用户切换到测试渠道继续追问：按第一性原理自动合流进入同一条会话
	if _, err := receive.Handle(ctx, inDemo, conversation.ReceiveParams{
		ChannelID: testCh.ID, From: "omni-alex", FromName: "陈晓明",
		Text: "我换手机过来了，刚在网页问的那个订单 888 现在出单号了吗？",
	}); err != nil {
		return err
	}
	if _, err := reply.Handle(ctx, agent, r1.ConversationID, conversation.ReplyBody{
		ChannelID: testCh.ID,
		Text:      "已经出单号啦，单号 SF1029384756，预计今天下午寄出。",
	}); err != nil {
		return err
	}
	if _, err := receive.Handle(ctx, inDemo, conversation.ReceiveParams{
		ChannelID: testCh.ID, From: "omni-alex", FromName: "陈晓明",
		Text: "太好了，顺便问下能帮我改成顺丰加急吗？",
	}); err != nil {
		return err
	}

	// 给跨渠道示范会话补上标签和属性，便于一眼识别
	var vipTagID string
	_ = db.NewRaw("SELECT id FROM tags WHERE tenant_id = ? AND name = 'VIP'", inDemo.Tenant).Scan(ctx, &vipTagID)
	if vipTagID != "" {
		_, _ = conversation.NewAddContactTag(db, down).Handle(ctx, inDemo, r1.ConversationID, vipTagID)
	}
	_, _ = conversation.NewPatchAttributes(db, down).Handle(ctx, inDemo, r1.ConversationID, map[string]any{
		"issue_type": "物流", "order_no": "ORD-20261126-888",
	})

	// 2. 待手动合并的跨渠道重复线索：林小雨在官网和测试渠道各有 1 条打开会话，方便演示一键合并联系人+会话
	if _, err := receive.Handle(ctx, inDemo, conversation.ReceiveParams{
		ChannelID: widgetCh.ID, From: "widget-linxiaoyu", FromName: "林小雨（官网访客）",
		Text: "你好，我刚才在外面问过会员升级的事，这里能帮我核对下账户吗？",
	}); err != nil {
		return err
	}
	if _, err := receive.Handle(ctx, inDemo, conversation.ReceiveParams{
		ChannelID: testCh.ID, From: "ext-linxiaoyu", FromName: "林小雨（外部渠道）",
		Text: "你好，我是林小雨，邮箱 lxy@example.com，请问升级专业版后发票怎么开？",
	}); err != nil {
		return err
	}

	// 刷新新增示例消息的全文搜索索引
	var itemIDs []string
	if err := db.NewSelect().Model((*conversation.Item)(nil)).ColumnExpr("id::text").
		Where("tenant_id = ? AND kind IN (?) AND actor_type <> ?",
			inDemo.Tenant, bun.List([]conversation.ItemKind{conversation.Message, conversation.Note}), conversation.SystemActor).
		OrderExpr("id").Scan(ctx, &itemIDs); err != nil {
		return errors.Wrap(err, "list seed searchable items for omnichannel")
	}
	if len(itemIDs) > 0 {
		if err := conversation.SearchIndex.Refresh(ctx, db, conversation.LoadSearchDocs, itemIDs...); err != nil {
			return err
		}
	}
	fmt.Fprintln(out, "已在示例工作区中创建跨渠道合并演示会话与待合并重复联系人")
	return nil
}
