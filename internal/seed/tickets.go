package seed

import (
	"context"
	"fmt"
	"io"

	"github.com/cockroachdb/errors"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/login"
	"github.com/uptrace/bun"

	"agents-desk/internal/attribute"
	"agents-desk/internal/conversation"
	"agents-desk/internal/tickettype"
)

// seedTicketTypes 在示例工作区中写入默认工单类型及各自自定义字段，已存在的跳过。
func seedTicketTypes(ctx context.Context, out io.Writer, db *bun.DB, inDemo identity.Subject) error {
	var teamID string
	if err := db.NewRaw("SELECT id FROM teams WHERE tenant_id = ? AND name = '一线客服'", inDemo.Tenant).Scan(ctx, &teamID); err != nil {
		return errors.Wrap(err, "find demo team for ticket types")
	}
	type seedDef struct {
		params tickettype.CreateParams
		fields []attribute.CreateParams
	}
	defs := []seedDef{
		{
			params: tickettype.CreateParams{
				Name:              "充值问题",
				Description:       "处理客户充值未到账、扣款异常等支付相关问题",
				DefaultTeamID:     &teamID,
				DefaultVisibility: tickettype.VisibilityAll,
			},
			fields: []attribute.CreateParams{
				{Key: "order_no", Name: "订单号", Description: "支付或充值单号", Type: attribute.TypeText},
				{Key: "payment_channel", Name: "支付渠道", Description: "客户使用的支付方式", Type: attribute.TypeSelect, Options: []string{"UPI", "Paytm", "银行卡", "其他"}},
				{Key: "amount", Name: "充值金额", Description: "涉及的交易金额", Type: attribute.TypeNumber},
			},
		},
		{
			params: tickettype.CreateParams{
				Name:              "Bug 反馈",
				Description:       "记录产品功能故障、界面异常与技术排查进展",
				DefaultTeamID:     &teamID,
				DefaultVisibility: tickettype.VisibilityAll,
			},
			fields: []attribute.CreateParams{
				{Key: "platform", Name: "客户端平台", Description: "问题出现的端类型", Type: attribute.TypeSelect, Options: []string{"Web", "Android", "iOS"}},
				{Key: "severity", Name: "严重程度", Description: "故障影响级别", Type: attribute.TypeSelect, Options: []string{"一般", "严重", "阻塞"}},
			},
		},
		{
			params: tickettype.CreateParams{
				Name:              "内部退款审批",
				Description:       "内部跨团队核实与审批客户退款，仅工作区成员可见",
				DefaultTeamID:     &teamID,
				DefaultVisibility: tickettype.VisibilityMembers,
			},
			fields: []attribute.CreateParams{
				{Key: "refund_amount", Name: "退款金额", Description: "申请退回的金额", Type: attribute.TypeNumber},
				{Key: "reason", Name: "退款原因", Description: "人工核实的退款理由", Type: attribute.TypeText},
			},
		},
	}

	createType := tickettype.NewCreate(db)
	createAttr := attribute.NewCreate(db)
	createdTypes := 0
	for _, def := range defs {
		var typeID string
		created, err := createType.Handle(ctx, inDemo, def.params)
		switch {
		case errors.Is(err, tickettype.ErrNameTaken):
			if err := db.NewRaw("SELECT id FROM ticket_types WHERE tenant_id = ? AND lower(name) = lower(?)", inDemo.Tenant, def.params.Name).Scan(ctx, &typeID); err != nil {
				return errors.Wrap(err, "find existing ticket type")
			}
		case err != nil:
			return err
		default:
			typeID = created.ID
			createdTypes++
		}
		for _, field := range def.fields {
			field.Target = attribute.TargetTicket
			field.TicketTypeID = &typeID
			_, err := createAttr.Handle(ctx, inDemo, field)
			if err != nil && !errors.Is(err, attribute.ErrKeyTaken) {
				return err
			}
		}
	}
	if createdTypes > 0 {
		fmt.Fprintln(out, "已在示例工作区中创建", createdTypes, "个示例工单类型")
	} else {
		fmt.Fprintln(out, "示例工作区已有示例工单类型，跳过")
	}
	return nil
}

// seedTickets 在示例工作区中写入 3 张示例工单（含 1 张关联多会话的聚合故障工单、1 张等待客户补充的 Bug 单和 1 张仅成员可见的内部审批单），已存在时跳过。
func seedTickets(ctx context.Context, out io.Writer, db *bun.DB, memberLogins *login.Realm, inDemo identity.Subject, down conversation.Downstream) error {
	existing, err := db.NewSelect().Table("tickets").Where("tenant_id = ?", inDemo.Tenant).Count(ctx)
	if err != nil {
		return errors.Wrap(err, "count seed tickets")
	}
	if existing > 0 {
		fmt.Fprintln(out, "示例工作区已有示例工单，跳过")
		return nil
	}
	var convRows []struct {
		ID        string `bun:"id"`
		ContactID string `bun:"contact_id"`
	}
	if err := db.NewSelect().Table("conversations").Column("id", "contact_id").
		Where("tenant_id = ? AND kind = ? AND contact_id IS NOT NULL", inDemo.Tenant, conversation.Service).
		OrderExpr("created_at ASC, id ASC").Limit(5).Scan(ctx, &convRows); err != nil {
		return errors.Wrap(err, "load conversations for seed tickets")
	}
	if len(convRows) < 5 {
		fmt.Fprintln(out, "示例工作区已有示例工单，跳过")
		return nil
	}

	typeIDByName := map[string]string{}
	var typeRows []struct {
		ID   string `bun:"id"`
		Name string `bun:"name"`
	}
	if err := db.NewSelect().Table("ticket_types").Column("id", "name").
		Where("tenant_id = ?", inDemo.Tenant).Scan(ctx, &typeRows); err != nil {
		return errors.Wrap(err, "load ticket types for seed")
	}
	for _, r := range typeRows {
		typeIDByName[r.Name] = r.ID
	}

	managerRef, err := memberLogins.Lookup(ctx, login.Email("manager@example.com"))
	if err != nil {
		return err
	}
	agentRef, err := memberLogins.Lookup(ctx, login.Email("agent@example.com"))
	if err != nil {
		return err
	}

	create := conversation.NewCreateTicket(db, down)
	setStatus := conversation.NewSetTicketStatus(db, down)
	addNote := conversation.NewAddTicketNote(db, down)
	publish := conversation.NewPublishTicketUpdate(db, down)
	typePtr := func(name string) *string {
		id := typeIDByName[name]
		if id == "" {
			return nil
		}
		return &id
	}

	// 1. 聚合故障工单：一次关联 3 位受影响印度客户
	t1, err := create.Handle(ctx, inDemo, conversation.CreateTicketParams{
		TypeID:               typePtr("充值问题"),
		Title:                "UPI 支付通道延迟掉单统一排查",
		Description:          "多位印度客户反馈 UPI 扣款成功但余额未到账，已归集全部受影响客户由支付团队集中核对。",
		Visibility:           tickettype.VisibilityAll,
		Priority:             conversation.High,
		AssigneeID:           &managerRef.ID,
		SourceConversationID: &convRows[0].ID,
		ContactIDs:           []string{convRows[1].ContactID, convRows[2].ContactID},
		Attributes: map[string]any{
			"payment_channel": "UPI",
			"order_no":        "UPI-BATCH-202611",
			"amount":          4999,
		},
	})
	if err != nil {
		return err
	}
	if _, err := setStatus.Handle(ctx, inDemo, t1.ID, conversation.TicketInProgress); err != nil {
		return err
	}
	if _, err := addNote.Handle(ctx, inDemo, t1.ID, "技术侧已定位到 UPI 回调队列积压，正在补单核对，预计 20 分钟内恢复。请一线同事和印度代理继续把同类客户挂到本工单。", []string{agentRef.ID}); err != nil {
		return err
	}
	if _, err := publish.Handle(ctx, inDemo, t1.ID, conversation.PublishTicketUpdateBody{
		Text: "我们已确认当前 UPI 充值存在短暂延迟，技术团队正在加急补单，资金安全不会丢失，恢复后将第一时间通知您。",
	}); err != nil {
		return err
	}

	// 2. 等待客户补充信息的 Bug 单
	t2, err := create.Handle(ctx, inDemo, conversation.CreateTicketParams{
		TypeID:               typePtr("Bug 反馈"),
		Title:                "Android 客户端切换语言后偶发白屏",
		Description:          "客户反馈在 Android App 内切换到印地语后进入充值页白屏，需要对方补充系统版本和复现录屏。",
		Visibility:           tickettype.VisibilityAll,
		Priority:             conversation.Normal,
		AssigneeID:           &agentRef.ID,
		SourceConversationID: &convRows[3].ID,
		Attributes: map[string]any{
			"platform": "Android",
			"severity": "严重",
		},
	})
	if err != nil {
		return err
	}
	if _, err := setStatus.Handle(ctx, inDemo, t2.ID, conversation.TicketWaiting); err != nil {
		return err
	}

	// 3. 仅成员可见的内部退款审批单
	if _, err := create.Handle(ctx, inDemo, conversation.CreateTicketParams{
		TypeID:               typePtr("内部退款审批"),
		Title:                "大额重复扣款人工退款复核",
		Description:          "财务复核客户两笔重复扣款流水，核实无误后原路退回第二笔款项，客户侧不可见内部审批过程。",
		Visibility:           tickettype.VisibilityMembers,
		Priority:             conversation.High,
		AssigneeID:           &managerRef.ID,
		SourceConversationID: &convRows[4].ID,
		Attributes: map[string]any{
			"refund_amount": 2500,
			"reason":        "支付网关超时重试导致重复扣款",
		},
	}); err != nil {
		return err
	}

	fmt.Fprintln(out, "已在示例工作区中创建 3 个示例工单")
	return nil
}
