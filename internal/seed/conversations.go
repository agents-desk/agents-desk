package seed

import (
	"context"
	"fmt"
	"io"

	"github.com/cockroachdb/errors"
	"github.com/go-tenon/tenon/v2/authz"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/login"
	"github.com/uptrace/bun"

	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
	"agents-desk/internal/contact"
	"agents-desk/internal/conversation"
	"agents-desk/internal/member"
	"agents-desk/internal/tag"
)

// seedInternalChats 在示例工作区中写入 1 个全员协作群聊和 1 条主管理员与坐席的单聊（含示例消息），已存在时跳过。
func seedInternalChats(ctx context.Context, out io.Writer, db *bun.DB, memberLogins *login.Realm, inDemo identity.Subject, down conversation.Downstream) error {
	existing, err := db.NewSelect().Table("chats").Where("tenant_id = ?", inDemo.Tenant).Count(ctx)
	if err != nil {
		return errors.Wrap(err, "count seed chats")
	}
	if existing > 0 {
		fmt.Fprintln(out, "示例工作区已有示例内部聊天，跳过")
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
	agentRef, err := memberLogins.Lookup(ctx, login.Email("agent@example.com"))
	if err != nil {
		return err
	}

	subOwner := identity.Subject{Type: member.Type, ID: ownerRef.ID, Tenant: inDemo.Tenant, Permissions: auth.WithBase(auth.Owner.Permissions)}
	subManager := identity.Subject{Type: member.Type, ID: managerRef.ID, Tenant: inDemo.Tenant, Permissions: auth.WithBase(auth.Owner.Permissions)}
	subAgent := identity.Subject{Type: member.Type, ID: agentRef.ID, Tenant: inDemo.Tenant, Permissions: auth.WithBase(auth.Owner.Permissions)}

	createGroup := conversation.NewCreateGroupChat(db, down)
	createDM := conversation.NewCreateDirectChat(db, down)
	sendMsg := conversation.NewSendChatMessage(db, down)

	grp, err := createGroup.Handle(ctx, subOwner, conversation.CreateGroupChatParams{
		Name:      "中印客服协作群",
		MemberIDs: []string{managerRef.ID, agentRef.ID},
	})
	if err != nil {
		return err
	}
	if _, err := sendMsg.Handle(ctx, subOwner, grp.ID, conversation.SendChatMessageBody{
		Text: "欢迎大家使用内部聊天！客户侧异常单可以直接在这里同步进展，跨语言消息会自动互译。",
	}); err != nil {
		return err
	}
	if _, err := sendMsg.Handle(ctx, subManager, grp.ID, conversation.SendChatMessageBody{
		Text:     "收到！刚刚 UPI 掉单的 3 位客户已经全部挂到工单 #1 了，技术侧预计 20 分钟内恢复。",
		Mentions: []string{agentRef.ID},
	}); err != nil {
		return err
	}
	if _, err := sendMsg.Handle(ctx, subAgent, grp.ID, conversation.SendChatMessageBody{
		Text: "Got it, I will notify the waiting customers right away once ticket #1 updates.",
	}); err != nil {
		return err
	}

	dm, err := createDM.Handle(ctx, subOwner, conversation.CreateDirectChatParams{
		ParticipantID: agentRef.ID,
	})
	if err != nil {
		return err
	}
	if _, err := sendMsg.Handle(ctx, subAgent, dm.ID, conversation.SendChatMessageBody{
		Text: "Hi boss, Rahul just sent his bank receipt for order #A1029384. Should we prioritize the refund?",
	}); err != nil {
		return err
	}
	if _, err := sendMsg.Handle(ctx, subOwner, dm.ID, conversation.SendChatMessageBody{
		Text: "收到，我来通知财务优先复核这一笔，你先稳住客户情绪。",
	}); err != nil {
		return err
	}

	fmt.Fprintln(out, "已在示例工作区中创建 2 个示例内部聊天")
	return nil
}

// seedChat 是一个示例会话：客户在测试渠道中的编号、资料以及按顺序的消息，agent 为 true 的由坐席回复。
type seedChat struct {
	from, name string
	userID     string // 非空时设为已登录用户（user），否则为线索（lead）
	email      string
	location   string
	timeZone   string
	referrer   string
	notes      string
	turns      []seedTurn
}

// seedTurn 是示例会话中的一条消息。
type seedTurn struct {
	agent bool
	text  string
}

// seedChats 是示例会话：客户用英语、印地语、Hinglish 提问，最后一条是客户发的会话在等待回复。
var seedChats = []seedChat{
	{
		from: "rahul", name: "Rahul Sharma", userID: "u-1001", email: "rahul.sharma@example.com",
		location: "Mumbai, India", timeZone: "Asia/Kolkata", referrer: "https://shop.example.com/orders",
		notes: "老客户，经常在周末下单",
		turns: []seedTurn{{false, "mera order abhi tak nahi aaya, 3 din ho gaye"}, {true, "您好，我帮您查一下订单，请稍等"}, {false, "theek hai, kab tak aayega?"}},
	},
	{
		from: "priya", name: "Priya Nair", userID: "u-1002", email: "priya.nair@example.com",
		location: "Bengaluru, India", timeZone: "Asia/Kolkata", referrer: "https://shop.example.com/wallet",
		turns: []seedTurn{{false, "My withdrawal has been pending for two days"}},
	},
	{
		from: "visitor-7f3a", location: "New Delhi, India", timeZone: "Asia/Kolkata", referrer: "https://shop.example.com/pricing",
		turns: []seedTurn{{false, "आप कौन से भुगतान तरीके स्वीकार करते हैं?"}, {true, "我们支持 UPI、银行卡和钱包"}},
	},
	{
		from: "anil", name: "Anil Kumar", userID: "u-1003", email: "anil.kumar@example.com",
		location: "Hyderabad, India", timeZone: "Asia/Kolkata",
		turns: []seedTurn{{false, "refund kab tak aayega?"}},
	},
	{
		from: "sneha", name: "Sneha Iyer", userID: "u-1004", email: "sneha.iyer@example.com",
		location: "Chennai, India", timeZone: "Asia/Kolkata", referrer: "https://shop.example.com/login",
		turns: []seedTurn{{false, "I can't log in, it says the code is wrong"}, {true, "请您退出后重新获取一次验证码"}, {false, "Still not working"}},
	},
	{
		from: "vikram", name: "Vikram Singh", userID: "u-1005", email: "vikram.singh@example.com",
		location: "Pune, India", timeZone: "Asia/Kolkata",
		turns: []seedTurn{{false, "payment account kaise change kare"}, {true, "在“我的 → 收款账户”中修改"}},
	},
	{
		from: "visitor-2c91", referrer: "https://shop.example.com/checkout",
		turns: []seedTurn{{false, "क्या इस कीमत में टैक्स शामिल है?"}},
	},
	{
		from: "meera", name: "Meera Joshi", userID: "u-1006", email: "meera.joshi@example.com",
		location: "Singapore", timeZone: "Asia/Singapore",
		turns: []seedTurn{{false, "I want to cancel my order"}},
	},
	{
		from: "arjun", name: "Arjun Das", email: "arjun.das@example.com",
		location: "Kolkata, India", timeZone: "Asia/Kolkata",
		turns: []seedTurn{{false, "seller ship hi nahi kar raha"}, {true, "我们已经联系卖家，今天之内回复您"}},
	},
	{
		from: "kavya", name: "Kavya Reddy", userID: "u-1007", email: "kavya.reddy@example.com",
		location: "Bengaluru, India", timeZone: "Asia/Kolkata", referrer: "https://shop.example.com/promo",
		turns: []seedTurn{{false, "The coupon code doesn't work"}},
	},
}

// seedConversations 在示例工作区中建一个测试渠道，新会话进入团队收件箱“一线客服”，并写入示例会话。
// 示例工作区中已经有渠道时跳过。坐席的回复以 agent@ 的身份发出。
func seedConversations(ctx context.Context, out io.Writer, db *bun.DB, roles *authz.Store, memberLogins *login.Realm, inDemo identity.Subject, channels channel.Registry, down conversation.Downstream) error {
	n, err := db.NewSelect().Model((*channel.Channel)(nil)).Where("tenant_id = ?", inDemo.Tenant).Count(ctx)
	if err != nil {
		return errors.Wrap(err, "count channels")
	}
	if n > 0 {
		fmt.Fprintln(out, "示例工作区已有渠道，跳过示例会话")
		return nil
	}
	var teamID string
	if err := db.NewRaw("SELECT id FROM teams WHERE tenant_id = ? AND name = '一线客服'", inDemo.Tenant).Scan(ctx, &teamID); err != nil {
		return errors.Wrap(err, "find demo team")
	}
	ch, err := channel.NewCreate(db).Handle(ctx, inDemo, channel.CreateParams{Kind: channel.Test, Name: "测试渠道", TeamID: &teamID})
	if err != nil {
		return err
	}
	ref, err := memberLogins.Lookup(ctx, login.Email("agent@example.com"))
	if err != nil {
		return err
	}
	// 坐席的身份和权限与他在请求中的相同
	agent, err := member.Resolve(db, roles)(identity.WithTenant(ctx, inDemo.Tenant), identity.Subject{Type: member.Type, ID: ref.ID})
	if err != nil {
		return err
	}
	receive, reply, closeConv := conversation.NewReceive(db, channels, down), conversation.NewReply(db, down), conversation.NewClose(db, down)
	addConvTag := conversation.NewAddTag(db, down)
	patchConvAttr := conversation.NewPatchAttributes(db, down)
	addContactTag := conversation.NewAddContactTag(db, down)
	patchContactAttr := conversation.NewPatchContactAttributes(db, down)
	tagsByName := map[string]string{}
	var demoTags []tag.Tag
	if err := db.NewSelect().Model(&demoTags).Where("tenant_id = ?", inDemo.Tenant).Scan(ctx); err != nil {
		return errors.Wrap(err, "load demo tags")
	}
	for _, t := range demoTags {
		tagsByName[t.Name] = t.ID
	}
	for i, chat := range seedChats {
		var id string
		for _, turn := range chat.turns {
			if turn.agent {
				if _, err := reply.Handle(ctx, agent, id, conversation.ReplyBody{Text: turn.text}); err != nil {
					return err
				}
				continue
			}
			res, err := receive.Handle(ctx, inDemo, conversation.ReceiveParams{ChannelID: ch.ID, From: chat.from, FromName: chat.name, Text: turn.text})
			if err != nil {
				return err
			}
			id = res.ConversationID
		}
		// 补充示例联系人的类型和资料，方便联系人列表、筛选和资料页演示
		if chat.userID != "" || chat.email != "" || chat.location != "" || chat.timeZone != "" || chat.referrer != "" || chat.notes != "" {
			q := db.NewUpdate().Model((*contact.Contact)(nil)).
				Set("email = ?", chat.email).
				Set("location = ?", chat.location).
				Set("time_zone = ?", chat.timeZone).
				Set("referrer = ?", chat.referrer).
				Set("notes = ?", chat.notes).
				Where("id = (SELECT contact_id FROM contact_identities WHERE channel_id = ? AND external_id = ?)", ch.ID, chat.from)
			if chat.userID != "" {
				q = q.Set("external_user_id = ?", chat.userID)
			}
			if _, err := q.Exec(ctx); err != nil {
				return errors.Wrap(err, "enrich seed contact")
			}
			if chat.userID != "" {
				if _, err := db.NewUpdate().Table("contact_identities").
					Set("verified = ?", true).
					Where("channel_id = ? AND external_id = ?", ch.ID, chat.from).Exec(ctx); err != nil {
					return errors.Wrap(err, "mark seed contact identity verified")
				}
			}
		}
		// 给部分示例会话和联系人打上标签和自定义属性，方便直接体验筛选和详情编辑
		switch i {
		case 0:
			if tid := tagsByName["待跟进"]; tid != "" {
				if _, err := addConvTag.Handle(ctx, inDemo, id, tid); err != nil {
					return err
				}
			}
			if tid := tagsByName["VIP"]; tid != "" {
				if _, err := addContactTag.Handle(ctx, inDemo, id, tid); err != nil {
					return err
				}
			}
			if _, err := patchConvAttr.Handle(ctx, inDemo, id, map[string]any{"issue_type": "物流", "order_no": "ORD-20261120-001"}); err != nil {
				return err
			}
			if _, err := patchContactAttr.Handle(ctx, inDemo, id, map[string]any{"plan": "专业版", "is_vip": true}); err != nil {
				return err
			}
		case 3:
			if tid := tagsByName["退款"]; tid != "" {
				if _, err := addConvTag.Handle(ctx, inDemo, id, tid); err != nil {
					return err
				}
			}
			if _, err := patchConvAttr.Handle(ctx, inDemo, id, map[string]any{"issue_type": "退款"}); err != nil {
				return err
			}
		case 4:
			if tid := tagsByName["Bug"]; tid != "" {
				if _, err := addConvTag.Handle(ctx, inDemo, id, tid); err != nil {
					return err
				}
			}
			if _, err := patchConvAttr.Handle(ctx, inDemo, id, map[string]any{"issue_type": "账号"}); err != nil {
				return err
			}
		case 5:
			// 关闭一个已回复完毕的示例会话，生成真实的关闭轮次记录
			if _, err := closeConv.Handle(ctx, agent, id); err != nil {
				return err
			}
		}
	}
	var itemIDs []string
	if err := db.NewSelect().Model((*conversation.Item)(nil)).ColumnExpr("id::text").
		Where("tenant_id = ? AND kind IN (?) AND actor_type <> ?",
			inDemo.Tenant, bun.List([]conversation.ItemKind{conversation.Message, conversation.Note}), conversation.SystemActor).
		OrderExpr("id").Scan(ctx, &itemIDs); err != nil {
		return errors.Wrap(err, "list seed searchable items")
	}
	if len(itemIDs) > 0 {
		if err := conversation.SearchIndex.Refresh(ctx, db, conversation.LoadSearchDocs, itemIDs...); err != nil {
			return err
		}
	}
	fmt.Fprintln(out, "已在示例工作区中创建测试渠道和", len(seedChats), "个示例会话")
	return nil
}
