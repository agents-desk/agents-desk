package conversation_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/broadcast/broadcasttest"
	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/page"

	"agents-desk/internal/apptest"
	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
	"agents-desk/internal/contact"
	"agents-desk/internal/conversation"
	"agents-desk/internal/member"
	"agents-desk/internal/tenant"
)

func TestListContactConversationsUnifiedAndVisibility(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := apptest.New(t)
	createTenant := tenant.NewCreate(env.DB, env.Roles, env.MemberLogins, tenant.Addresses{})
	alpha, err := createTenant.Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "Alpha", Slug: "alpha", OwnerEmail: "owner@alpha.test", OwnerName: "Owner", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	beta, err := createTenant.Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "Beta", Slug: "beta", OwnerEmail: "owner@beta.test", OwnerName: "OwnerB", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	sysAlpha := identity.Subject{Type: identity.System, ID: "sync", Tenant: alpha.ID}
	agentRole, err := env.Roles.RoleByCode(ctx, "agent", alpha.ID)
	if err != nil {
		t.Fatal(err)
	}
	addMember := member.NewAdd(env.DB, env.Roles, env.MemberLogins, env.Files)
	alice, err := addMember.Handle(ctx, sysAlpha, member.AddParams{Email: "alice@alpha.test", Name: "Alice", Password: "password", RoleID: agentRole.ID})
	if err != nil {
		t.Fatal(err)
	}

	subOwner := identity.Subject{Type: member.Type, ID: alpha.OwnerID, Tenant: alpha.ID, Permissions: auth.WithBase(auth.RolePermissions(auth.ScopeAll, nil))}
	subAlice := identity.Subject{Type: member.Type, ID: alice.ID, Tenant: alpha.ID, Permissions: auth.WithBase(auth.RolePermissions(auth.ScopeAll, nil))}
	subBeta := identity.Subject{Type: member.Type, ID: beta.OwnerID, Tenant: beta.ID, Permissions: auth.WithBase(auth.RolePermissions(auth.ScopeAll, nil))}

	// 创建工作区公共测试渠道 + Alice 的个人 Telegram 商务渠道
	aliceID := alice.ID
	pubCh := &channel.Channel{
		ID: "019a0000-0000-7000-8100-000000000001", TenantID: alpha.ID, Kind: channel.Test, Audience: channel.AudiencePartner,
		Name: "商务客服机器人", Settings: map[string]any{}, Enabled: true,
	}
	tgAcct := &channel.Channel{
		ID: "019a0000-0000-7000-8100-000000000002", TenantID: alpha.ID, Kind: channel.TelegramAccount, Audience: channel.AudiencePartner,
		Name: "Alice TG (@alice_bd)", Settings: map[string]any{}, OwnerMemberID: &aliceID, Enabled: true,
	}
	for _, ch := range []*channel.Channel{pubCh, tgAcct} {
		if _, err := env.DB.NewInsert().Model(ch).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}

	reg := channel.DefaultRegistry()
	reg[channel.TelegramAccount] = &b2bRecordingConnector{}
	hub := broadcast.New(broadcasttest.NewBackend())
	t.Cleanup(func() { _ = hub.Close() })
	down := conversation.Downstream{Hub: hub, Roles: env.Roles}

	receive := conversation.NewReceive(env.DB, reg, down)
	listContactConvs := conversation.NewListContactConversations(env.DB)
	getContact := contact.NewGet(env.DB)

	t1 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Minute)

	// 1. 外部商户先通过公共商务渠道发起一条服务型会话，并随后关闭
	svcRec, err := receive.Handle(ctx, sysAlpha, conversation.ReceiveParams{
		ChannelID:  pubCh.ID,
		From:       "partner-pub-1",
		FromName:   "Rahul Merchant",
		ExternalID: "pub-msg-1",
		Text:       "Need settlement report",
		CreatedAt:  &t1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conversation.NewClose(env.DB, down).Handle(ctx, subAlice, svcRec.ConversationID); err != nil {
		t.Fatal(err)
	}
	var contactID string
	if err := env.DB.NewRaw("SELECT contact_id FROM conversations WHERE id = ?", svcRec.ConversationID).Scan(ctx, &contactID); err != nil {
		t.Fatal(err)
	}

	// 2. 同一位商户在 Alice 的个人 Telegram 号上发来一条商务单聊消息（绑定到同一联系人）
	if _, err := env.DB.NewInsert().Model(&contact.Identity{
		TenantID: alpha.ID, ChannelID: tgAcct.ID, ExternalID: "tg-user-88", ContactID: contactID, CreatedAt: t2,
	}).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	tgRec, err := receive.Handle(ctx, sysAlpha, conversation.ReceiveParams{
		ChannelID:      tgAcct.ID,
		ExternalChatID: "user:88",
		From:           "tg-user-88",
		FromName:       "Rahul Merchant",
		ExternalID:     "user:88:101",
		Text:           "Ping on Telegram about contract",
		CreatedAt:      &t2,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 3. Alice 查询该联系人的会话：同时看到个人 Telegram 商务单聊（更新，排在前）与已关闭的公共服务型会话，数量与 ConversationCount 一致
	aliceDetail, err := getContact.Handle(ctx, subAlice, contactID)
	if err != nil {
		t.Fatal(err)
	}
	aliceList, err := listContactConvs.Handle(ctx, subAlice, &conversation.ListContactConversationsInput{
		ID: contactID, CursorParams: page.CursorParams{PerPage: 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	if aliceDetail.ConversationCount != 2 || len(aliceList.Items) != 2 {
		t.Fatalf("Alice 看到的会话数应一致且为 2：count=%d items=%+v", aliceDetail.ConversationCount, aliceList.Items)
	}
	if aliceList.Items[0].ID != tgRec.ConversationID || aliceList.Items[0].Kind != conversation.Chat ||
		aliceList.Items[0].ChatScope != conversation.ChatExternal || aliceList.Items[0].ChatMode != conversation.ChatDirect ||
		aliceList.Items[0].Status != "" || aliceList.Items[0].Channel == nil || aliceList.Items[0].Channel.Kind != channel.TelegramAccount ||
		aliceList.Items[0].Channel.OwnerMemberID == nil || *aliceList.Items[0].Channel.OwnerMemberID != alice.ID ||
		aliceList.Items[0].Preview != "Ping on Telegram about contract" || !aliceList.Items[0].Unread || aliceList.Items[0].UnreadCount != 1 {
		t.Fatalf("第 1 条应为个人 Telegram 商务单聊：%+v", aliceList.Items[0])
	}
	if aliceList.Items[1].ID != svcRec.ConversationID || aliceList.Items[1].Kind != conversation.Service ||
		aliceList.Items[1].Status != conversation.Closed || aliceList.Items[1].ChatScope != "" || aliceList.Items[1].ChatMode != "" ||
		aliceList.Items[1].Channel == nil || aliceList.Items[1].Channel.ID != pubCh.ID ||
		aliceList.Items[1].Preview != "Need settlement report" {
		t.Fatalf("第 2 条应为已关闭的公共服务型会话：%+v", aliceList.Items[1])
	}

	// 4. 游标分页（PerPage=1）应稳定返回全部 2 条且不重不漏
	page1, err := listContactConvs.Handle(ctx, subAlice, &conversation.ListContactConversationsInput{
		ID: contactID, CursorParams: page.CursorParams{PerPage: 1},
	})
	if err != nil || len(page1.Items) != 1 || page1.Items[0].ID != tgRec.ConversationID || page1.NextCursor == "" {
		t.Fatalf("第 1 页分页异常：%+v %v", page1, err)
	}
	page2, err := listContactConvs.Handle(ctx, subAlice, &conversation.ListContactConversationsInput{
		ID: contactID, CursorParams: page.CursorParams{PerPage: 1, Cursor: page1.NextCursor},
	})
	if err != nil || len(page2.Items) != 1 || page2.Items[0].ID != svcRec.ConversationID || page2.NextCursor != "" {
		t.Fatalf("第 2 页分页异常：%+v %v", page2, err)
	}

	// 5. Alice 标记个人 Telegram 会话已读后，未读状态归零
	if err := conversation.NewMarkRead(env.DB, nil).Handle(ctx, subAlice, tgRec.ConversationID, tgRec.Item.Seq); err != nil {
		t.Fatal(err)
	}
	afterRead, err := listContactConvs.Handle(ctx, subAlice, &conversation.ListContactConversationsInput{
		ID: contactID, CursorParams: page.CursorParams{PerPage: 20},
	})
	if err != nil || afterRead.Items[0].Unread || afterRead.Items[0].UnreadCount != 0 {
		t.Fatalf("标记已读后应无未读：%+v %v", afterRead, err)
	}

	// 6. 私域隔离：Owner 虽有 ScopeAll，但未参与 Alice 的个人 Telegram 聊天，只能看到公共服务型会话
	ownerDetail, err := getContact.Handle(ctx, subOwner, contactID)
	if err != nil {
		t.Fatal(err)
	}
	ownerList, err := listContactConvs.Handle(ctx, subOwner, &conversation.ListContactConversationsInput{
		ID: contactID, CursorParams: page.CursorParams{PerPage: 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ownerDetail.ConversationCount != 1 || len(ownerList.Items) != 1 || ownerList.Items[0].ID != svcRec.ConversationID {
		t.Fatalf("未加入协作的 Owner 不应看到 Alice 的个人 Telegram 聊天：count=%d items=%+v", ownerDetail.ConversationCount, ownerList.Items)
	}

	// 7. Alice 将 Owner 拉入协作后，Owner 立即可以看到该 Telegram 会话，且计数与列表同步为 2
	if _, err := conversation.NewAddChatParticipants(env.DB, down).Handle(ctx, subAlice, tgRec.ConversationID, []string{alpha.OwnerID}); err != nil {
		t.Fatal(err)
	}
	ownerDetailAfter, err := getContact.Handle(ctx, subOwner, contactID)
	if err != nil {
		t.Fatal(err)
	}
	ownerListAfter, err := listContactConvs.Handle(ctx, subOwner, &conversation.ListContactConversationsInput{
		ID: contactID, CursorParams: page.CursorParams{PerPage: 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ownerDetailAfter.ConversationCount != 2 || len(ownerListAfter.Items) != 2 || ownerListAfter.Items[0].ID != tgRec.ConversationID {
		t.Fatalf("加入协作后 Owner 应看到个人 Telegram 聊天：count=%d items=%+v", ownerDetailAfter.ConversationCount, ownerListAfter.Items)
	}

	// 8. 标记服务型会话为垃圾后，计数与列表同时排除它
	if _, err := conversation.NewMarkSpam(env.DB, down).Handle(ctx, subAlice, svcRec.ConversationID, conversation.MarkSpamBody{}); err != nil {
		t.Fatal(err)
	}
	afterSpamDetail, err := getContact.Handle(ctx, subAlice, contactID)
	if err != nil {
		t.Fatal(err)
	}
	afterSpamList, err := listContactConvs.Handle(ctx, subAlice, &conversation.ListContactConversationsInput{
		ID: contactID, CursorParams: page.CursorParams{PerPage: 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	if afterSpamDetail.ConversationCount != 1 || len(afterSpamList.Items) != 1 || afterSpamList.Items[0].ID != tgRec.ConversationID {
		t.Fatalf("垃圾会话不应出现在联系人会话列表中：count=%d items=%+v", afterSpamDetail.ConversationCount, afterSpamList.Items)
	}

	// 9. 跨工作区隔离：Beta 工作区查 Alpha 的联系人返回空列表
	betaList, err := listContactConvs.Handle(ctx, subBeta, &conversation.ListContactConversationsInput{
		ID: contactID, CursorParams: page.CursorParams{PerPage: 20},
	})
	if err != nil || len(betaList.Items) != 0 {
		t.Fatalf("其他工作区不应看到任何会话：%+v %v", betaList, err)
	}
}

func TestListContactConversationsHTTP(t *testing.T) {
	t.Parallel()
	env := apptest.New(t)
	f := setup(t, env, "alpha")
	rec := f.receive(t, "rahul", "hello from widget", "")
	conv := f.get(t, rec.ConversationID)
	contactID := conv.Contact.ID

	api := rest.New(chi.NewRouter(), rest.Options{
		Tenant:   func(huma.Context) string { return f.agent.Tenant },
		Accounts: identity.Accounts{member.Type: nil},
	})
	validate := func(_ context.Context, tok string) (identity.Subject, error) {
		switch tok {
		case "valid":
			return f.agent, nil
		case "no-perm":
			return identity.Subject{Type: member.Type, ID: f.agent.ID, Tenant: f.agent.Tenant, Permissions: []string{string(auth.ContactsRead)}}, nil
		default:
			return identity.Subject{}, identity.ErrUnauthenticated.New()
		}
	}
	require := func(perms ...auth.Permission) func(*huma.Operation) {
		raw := make([]string, len(perms))
		for i, p := range perms {
			raw[i] = string(p)
		}
		return rest.RequireToken(api, validate, raw...)
	}
	conversation.RegisterRoutes(api, require, env.DB, channel.DefaultRegistry(), f.down)
	h := api.Handler()

	// 未携带令牌 -> 401
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/contacts/"+contactID+"/conversations", nil)
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("未认证应返回 401，实际 %d", w.Code)
	}

	// 缺少 conversations:read -> 403
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/contacts/"+contactID+"/conversations", nil)
	req.Header.Set("Authorization", "Bearer no-perm")
	h.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("缺少权限应返回 403，实际 %d", w.Code)
	}

	// 非法 UUID -> 422
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/contacts/not-a-uuid/conversations", nil)
	req.Header.Set("Authorization", "Bearer valid")
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非法 UUID 应返回 422，实际 %d", w.Code)
	}

	// 正常请求 -> 200 并返回对应会话
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/contacts/"+contactID+"/conversations?per_page=10", nil)
	req.Header.Set("Authorization", "Bearer valid")
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("正常请求应返回 200，实际 %d：%s", w.Code, w.Body.String())
	}
	var body page.Cursor[conversation.ContactConversationDTO]
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败：%v", err)
	}
	if len(body.Items) != 1 || body.Items[0].ID != rec.ConversationID || body.Items[0].Kind != conversation.Service {
		t.Fatalf("响应内容不符：%+v", body)
	}
}
