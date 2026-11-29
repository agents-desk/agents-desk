package widget

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/go-tenon/tenon/v2/apitoken"
	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/broadcast/broadcasttest"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/queue/queuetest"

	"agents-desk/internal/apptest"
	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
	"agents-desk/internal/contact"
	"agents-desk/internal/conversation"
	"agents-desk/internal/member"
	"agents-desk/internal/push"
	"agents-desk/internal/tenant"
)

// fixture 是一个测试的工作区、其中的聊天插件和调用者。
type fixture struct {
	env    *apptest.Env
	system identity.Subject // 工作区中的系统主体
	agent  identity.Subject // 工作区中可以看到全部会话的坐席
	widget *WidgetDTO
	tokens *apitoken.Store
}

// setup 创建工作区 slug 和其中的聊天插件。
func setup(t *testing.T, env *apptest.Env, slug string) fixture {
	t.Helper()
	ctx := context.Background()
	tn, err := tenant.NewCreate(env.DB, env.Roles, env.MemberLogins, tenant.Addresses{}).Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: slug, Slug: slug, OwnerEmail: "owner@" + slug + ".com", OwnerName: "owner", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	system := identity.Subject{Type: identity.System, ID: "test", Tenant: tn.ID}
	w, err := NewCreate(env.DB, env.Crypt).Handle(ctx, system, Changes{Name: "官网"})
	if err != nil {
		t.Fatal(err)
	}
	agent := identity.Subject{Type: member.Type, ID: tn.OwnerID, Tenant: tn.ID, Permissions: auth.WithBase(auth.RolePermissions(auth.ScopeAll, nil))}
	return fixture{env: env, system: system, agent: agent, widget: w, tokens: apitoken.NewStore(env.DB, apitoken.Config{Lifetime: time.Hour, IdleTimeout: time.Hour})}
}

// in 返回本次请求是聊天插件 id 的 context，与 Middleware 放入的相同；聊天插件停用或不存在时其中是 nil。
func (f fixture) in(t *testing.T, id string) context.Context {
	t.Helper()
	ch, err := findPublic(context.Background(), f.env.DB, id)
	if err != nil && !errors.Is(err, channel.ErrNotFound) {
		t.Fatal(err)
	}
	return context.WithValue(context.Background(), requestKey{}, ch)
}

// session 在聊天插件中建立会话，返回会话和令牌校验、Resolve 之后的联系人主体。
func (f fixture) session(t *testing.T, b SessionBody) (*SessionDTO, identity.Subject) {
	t.Helper()
	return f.sessionWithDown(t, b, conversation.Downstream{})
}

// sessionWithDown 在聊天插件中建立会话，传入 down 以便测试合并后推送。
func (f fixture) sessionWithDown(t *testing.T, b SessionBody, down conversation.Downstream) (*SessionDTO, identity.Subject) {
	t.Helper()
	ctx := f.in(t, f.widget.ID)
	s, err := NewStartSession(f.env.DB, f.env.Crypt, f.tokens, down).Handle(ctx, b, apitoken.Device{})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := f.tokens.Validate(ctx, s.Token)
	if err != nil {
		t.Fatal(err)
	}
	if sub, err = Resolve(f.env.DB)(ctx, sub); err != nil {
		t.Fatal(err)
	}
	return s, sub
}

// sign 返回用 secret 签名的用户身份。
func sign(t *testing.T, secret string, claims jwt.Claims, method jwt.SigningMethod) string {
	t.Helper()
	s, err := jwt.NewWithClaims(method, claims).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestSession 检查建立会话：访客编号识别同一位线索，产品后端签名的身份识别用户并更新他的资料，签名不对、过期、
// 没有有效期、换了密钥的身份被拒绝；令牌绑定聊天插件所在的工作区，在别的聊天插件中无效；停用的聊天插件不能建立会话。
func TestSession(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := apptest.New(t)
	f := setup(t, env, "alpha")

	// 线索：第一次得到新的访客编号，带上它是同一位线索，编号无效时是新的线索
	first, lead := f.session(t, SessionBody{})
	if first.VisitorID == "" || first.Contact.Verified || len(first.Contact.Audiences) != 1 || first.Contact.Audiences[0] != channel.AudienceCustomer || lead.Type != contact.Type || lead.ID != first.Contact.ID || lead.Tenant != f.system.Tenant {
		t.Fatalf("第一次：%+v，主体：%+v", first, lead)
	}
	again, _ := f.session(t, SessionBody{VisitorID: first.VisitorID})
	other, _ := f.session(t, SessionBody{VisitorID: "unknown"})
	if again.Contact.ID != lead.ID || again.VisitorID != first.VisitorID || other.Contact.ID == lead.ID || other.VisitorID == "unknown" {
		t.Fatalf("同一个访客编号：%+v，无效的编号：%+v", again, other)
	}

	// 用户：按签名的身份新建，带上之前的访客编号时把线索合并到用户并消费掉访客编号；再来时是同一个用户，名字按最新的身份更新
	inst, err := NewGetInstallation(env.DB, env.Crypt, "https://desk.example.com").Handle(ctx, f.system, f.widget.ID)
	if err != nil {
		t.Fatal(err)
	}
	exp := jwt.NewNumericDate(time.Now().Add(time.Hour))
	token := sign(t, inst.IdentitySecret, userClaims{RegisteredClaims: jwt.RegisteredClaims{Subject: "u-42", ExpiresAt: exp}, Name: "Rahul", Email: "rahul@example.com"}, jwt.SigningMethodHS256)
	u1, user := f.session(t, SessionBody{VisitorID: first.VisitorID, UserToken: token, TimeZone: "Asia/Kolkata", Referrer: "https://shop.example.com/cart"})
	if !u1.Contact.Verified || u1.Contact.Name != "Rahul" || u1.Contact.Email != "rahul@example.com" || u1.VisitorID != "" || user.ID == lead.ID || u1.Contact.TimeZone != "Asia/Kolkata" {
		t.Fatalf("用户：%+v", u1)
	}
	// 合并后旧线索令牌立即失效；用旧访客编号登出后拿到的是新的访客编号，不会冒用已登录用户
	if _, err := f.tokens.Validate(ctx, first.Token); !errors.Is(err, apitoken.ErrInvalid) {
		t.Errorf("合并后旧线索令牌应当失效：%v", err)
	}
	afterLogout, freshLead := f.session(t, SessionBody{VisitorID: first.VisitorID})
	if afterLogout.Contact.Verified || afterLogout.VisitorID == first.VisitorID || freshLead.ID == user.ID {
		t.Fatalf("登出后回到访客：%+v", afterLogout)
	}
	renamed := sign(t, inst.IdentitySecret, userClaims{RegisteredClaims: jwt.RegisteredClaims{Subject: "u-42", ExpiresAt: exp}, Name: "Rahul Sharma"}, jwt.SigningMethodHS256)
	if u2, _ := f.session(t, SessionBody{UserToken: renamed}); u2.Contact.ID != user.ID || u2.Contact.Name != "Rahul Sharma" || u2.Contact.Email != "rahul@example.com" {
		t.Fatalf("改名后：%+v", u2)
	}

	// 无效的用户身份
	start := NewStartSession(env.DB, env.Crypt, f.tokens, conversation.Downstream{})
	past := jwt.NewNumericDate(time.Now().Add(-time.Minute))
	for name, bad := range map[string]string{
		"签名的密钥不对":  sign(t, "wrong-secret", userClaims{RegisteredClaims: jwt.RegisteredClaims{Subject: "u-42", ExpiresAt: exp}}, jwt.SigningMethodHS256),
		"已过期":      sign(t, inst.IdentitySecret, userClaims{RegisteredClaims: jwt.RegisteredClaims{Subject: "u-42", ExpiresAt: past}}, jwt.SigningMethodHS256),
		"没有有效期":    sign(t, inst.IdentitySecret, userClaims{RegisteredClaims: jwt.RegisteredClaims{Subject: "u-42"}}, jwt.SigningMethodHS256),
		"没有用户编号":   sign(t, inst.IdentitySecret, userClaims{RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: exp}}, jwt.SigningMethodHS256),
		"不是 HS256": sign(t, inst.IdentitySecret, userClaims{RegisteredClaims: jwt.RegisteredClaims{Subject: "u-42", ExpiresAt: exp}}, jwt.SigningMethodHS512),
		"不是 JWT":   "not-a-jwt",
	} {
		if _, err := start.Handle(f.in(t, f.widget.ID), SessionBody{UserToken: bad}, apitoken.Device{}); !errors.Is(err, ErrInvalidUserToken) {
			t.Errorf("%s：%v", name, err)
		}
	}
	// 更换密钥后旧密钥签名的身份无效
	if _, err := NewRotateSecret(env.DB, env.Crypt, "").Handle(ctx, f.system, f.widget.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := start.Handle(f.in(t, f.widget.ID), SessionBody{UserToken: token}, apitoken.Device{}); !errors.Is(err, ErrInvalidUserToken) {
		t.Errorf("更换密钥后：%v", err)
	}

	// 令牌在别的聊天插件中无效：联系人在那里没有身份
	second, err := NewCreate(env.DB, env.Crypt).Handle(ctx, f.system, Changes{Name: "App"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Resolve(env.DB)(f.in(t, second.ID), freshLead); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Errorf("别的聊天插件：%v", err)
	}
	// 停用的聊天插件查不到，不能建立会话
	if _, err := NewUpdate(env.DB).Handle(ctx, f.system, second.ID, UpdateBody{Changes: Changes{Name: "App"}, Enabled: false}); err != nil {
		t.Fatal(err)
	}
	if _, err := start.Handle(f.in(t, second.ID), SessionBody{}, apitoken.Device{}); !errors.Is(err, channel.ErrNotFound) {
		t.Errorf("停用的聊天插件：%v", err)
	}
}

// TestConversation 检查客户在聊天窗口中的往来：发起会话进入聊天插件的团队收件箱，重发同一条消息只记录一次；
// 坐席的回复由连接器推送到客户的频道并记为已送达；客户只看到对所有人可见的项，读到后回复记为已读、推送给成员；
// 别的客户和别的聊天插件看不到这个会话。
func TestConversation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := apptest.New(t)
	f := setup(t, env, "alpha")
	hub := broadcast.New(broadcasttest.NewBackend())
	t.Cleanup(func() { _ = hub.Close() })
	registry := channel.Registry{channel.Widget: NewConnector(hub)}
	down := conversation.Downstream{Sinks: []conversation.Sink{{Topic: conversation.DeliverTopic}}, Hub: hub, Roles: env.Roles}
	send := NewSendMessage(env.DB, conversation.NewReceive(env.DB, registry, down))

	_, visitor := f.session(t, SessionBody{})
	_, stranger := f.session(t, SessionBody{})
	in := f.in(t, f.widget.ID)

	// 发起会话；同一个 client_id 重发时是同一条
	sent, err := send.Handle(in, visitor, MessageBody{Text: "mera order nahi aaya", ClientID: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	resent, err := send.Handle(in, visitor, MessageBody{Text: "mera order nahi aaya", ClientID: "c1"})
	if err != nil || resent.Item.ID != sent.Item.ID {
		t.Fatalf("重发：%+v %v", resent, err)
	}
	// 别人用同一个 client_id 是他自己的消息
	if s, err := send.Handle(in, stranger, MessageBody{Text: "hello", ClientID: "c1"}); err != nil || s.ConversationID == sent.ConversationID {
		t.Fatalf("别人的同一个 client_id：%+v %v", s, err)
	}

	// 坐席写备注、回复；连接器把回复推送到客户的频道
	if _, err := conversation.NewAddNote(env.DB, down).Handle(ctx, f.agent, sent.ConversationID, conversation.NoteBody{Text: "查一下物流"}); err != nil {
		t.Fatal(err)
	}
	pubs := hub.Subscribe(Channel(f.widget.ID, visitor.ID))
	defer pubs.Close()
	reply, err := conversation.NewReply(env.DB, down).Handle(ctx, f.agent, sent.ConversationID, conversation.ReplyBody{Text: "您好，我帮您查一下"})
	if err != nil {
		t.Fatal(err)
	}
	deliver := conversation.NewDeliver(env.DB, registry)
	for _, job := range queuetest.Pending(t, env.DB, conversation.DeliverTopic) {
		if err := deliver.Job(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case msg := <-pubs.C():
		var ev push.Event
		if err := json.Unmarshal(msg.Data, &ev); err != nil || ev.ID != sent.ConversationID || ev.Seq != reply.Seq {
			t.Fatalf("推送：%+v %v", ev, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("没有收到推送")
	}

	// 客户看到的连续时间线：自己的消息和坐席的回复，没有备注和指派的系统事件
	stream := conversation.NewContactStream(env.DB)
	tl, err := stream.Handle(ctx, visitor, f.widget.ID, "", "", 100)
	if err != nil || len(tl.Items) != 2 || tl.Unread != 1 || tl.LatestConversation == nil || tl.LatestConversation.ID != sent.ConversationID ||
		tl.Items[0].Author.Type != conversation.ContactActor ||
		tl.Items[1].ID != reply.ID || tl.Items[1].Author.Type != conversation.MemberActor || tl.Items[1].Author.Name != "owner" {
		t.Fatalf("客户的连续时间线：%+v %v", tl, err)
	}

	// 客户读到回复：记为已读，成员收到推送
	memberPubs := hub.Subscribe(push.Channel(f.system.Tenant, f.agent.ID))
	defer memberPubs.Close()
	if err := conversation.NewMarkAllReadByContact(env.DB, down).Handle(ctx, visitor, f.widget.ID, reply.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-memberPubs.C():
	case <-time.After(5 * time.Second):
		t.Fatal("成员没有收到已读的推送")
	}
	timeline, err := conversation.NewTimeline(env.DB).Handle(ctx, f.agent, sent.ConversationID, reply.Seq-1, 1)
	if err != nil || len(timeline) != 1 || timeline[0].Delivery == nil || *timeline[0].Delivery != conversation.Read {
		t.Fatalf("坐席看到的送达状态：%+v %v", timeline, err)
	}
	if afterRead, err := stream.Handle(ctx, visitor, f.widget.ID, "", "", 100); err != nil || afterRead.Unread != 0 {
		t.Fatalf("读过之后：%+v %v", afterRead, err)
	}

	// 别的客户看不到 visitor 的消息；别的聊天插件隔离访客线索；成员不能以客户身份读取
	second, err := NewCreate(env.DB, env.Crypt).Handle(ctx, f.system, Changes{Name: "App"})
	if err != nil {
		t.Fatal(err)
	}
	if otherTL, err := stream.Handle(ctx, visitor, second.ID, "", "", 100); err != nil || len(otherTL.Items) != 0 {
		t.Errorf("别的聊天插件应隔离访客线索：%+v %v", otherTL, err)
	}
	if _, err := stream.Handle(ctx, f.agent, f.widget.ID, "", "", 100); !errors.Is(err, conversation.ErrForbidden) {
		t.Errorf("成员读取时间线：%v", err)
	}
	if err := conversation.NewMarkAllReadByContact(env.DB, down).Handle(ctx, f.agent, f.widget.ID, ""); !errors.Is(err, conversation.ErrForbidden) {
		t.Errorf("成员标记已读：%v", err)
	}
}

// TestManage 检查聊天插件的管理：默认的主题色，团队收件箱必须属于这个工作区，别的工作区读不到，修改不动身份验证密钥。
func TestManage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := apptest.New(t)
	alpha, beta := setup(t, env, "alpha"), setup(t, env, "beta")

	if alpha.widget.Appearance.Color != defaultColor || !alpha.widget.Enabled {
		t.Fatalf("新建的聊天插件：%+v", alpha.widget)
	}
	var betaTeam string
	if err := env.DB.NewRaw("INSERT INTO teams (id, created_at, updated_at, tenant_id, name) VALUES (?, now(), now(), ?, 'beta') RETURNING id",
		database.NewID(), beta.system.Tenant).Scan(ctx, &betaTeam); err != nil {
		t.Fatal(err)
	}
	if _, err := NewCreate(env.DB, env.Crypt).Handle(ctx, alpha.system, Changes{Name: "x", TeamID: &betaTeam}); !errors.Is(err, ErrTeamNotFound) {
		t.Errorf("别的工作区的团队收件箱：%v", err)
	}
	if _, err := NewGet(env.DB).Handle(ctx, beta.system, alpha.widget.ID); !errors.Is(err, channel.ErrNotFound) {
		t.Errorf("别的工作区读取：%v", err)
	}
	if _, err := NewUpdate(env.DB).Handle(ctx, beta.system, alpha.widget.ID, UpdateBody{Changes: Changes{Name: "x"}, Enabled: true}); !errors.Is(err, channel.ErrNotFound) {
		t.Errorf("别的工作区修改：%v", err)
	}
	if _, err := NewGetInstallation(env.DB, env.Crypt, "").Handle(ctx, beta.system, alpha.widget.ID); !errors.Is(err, channel.ErrNotFound) {
		t.Errorf("别的工作区读取嵌入代码：%v", err)
	}

	before, err := NewGetInstallation(env.DB, env.Crypt, "https://desk.example.com/").Handle(ctx, alpha.system, alpha.widget.ID)
	if err != nil {
		t.Fatal(err)
	}
	loc := Localization{
		DefaultLanguage: "zh-CN",
		Translations: map[string]LocalizedCopy{
			"zh-CN": {Greeting: "你好"},
			"en":    {Title: "Support", Greeting: "Hello"},
		},
	}
	w, err := NewUpdate(env.DB).Handle(ctx, alpha.system, alpha.widget.ID, UpdateBody{
		Changes: Changes{Name: "官网", Appearance: Appearance{Color: "#2BDD66"}, Localization: &loc},
		Enabled: true,
	})
	if err != nil || w.Localization.Translations["zh-CN"].Greeting != "你好" || w.Appearance.Color != "#2bdd66" {
		t.Fatalf("修改后：%+v %v", w, err)
	}
	after, err := NewGetInstallation(env.DB, env.Crypt, "https://desk.example.com/").Handle(ctx, alpha.system, alpha.widget.ID)
	if err != nil || after.IdentitySecret != before.IdentitySecret || len(after.IdentitySecret) != 43 {
		t.Fatalf("修改后的密钥：%q %q %v", before.IdentitySecret, after.IdentitySecret, err)
	}
	cfg, err := NewGetConfig(env.DB, env.Files).Handle(alpha.in(t, alpha.widget.ID))
	if err != nil || cfg.Greeting != "你好" || cfg.Appearance.Color != "#2bdd66" || cfg.Name != "官网" {
		t.Fatalf("公开设置：%+v %v", cfg, err)
	}
	enCfg, err := NewGetConfig(env.DB, env.Files).Handle(alpha.in(t, alpha.widget.ID), "en-US")
	if err != nil || enCfg.Name != "Support" || enCfg.Greeting != "Hello" {
		t.Fatalf("英文公开设置：%+v %v", enCfg, err)
	}

	// 更新网页聊天插件配置时保留 channels.settings.ai_reception
	if _, err := env.DB.NewRaw(`UPDATE channels SET settings = jsonb_set(settings, '{ai_reception}', '{"enabled":true,"mode":"ai_auto"}'::jsonb) WHERE id = ?`, alpha.widget.ID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	// 支持自定义 #rrggbb 十六进制颜色并标准化为小写，非法格式返回 ErrInvalidColor
	w, err = NewUpdate(env.DB).Handle(ctx, alpha.system, alpha.widget.ID, UpdateBody{
		Changes: Changes{Name: "官网", Appearance: Appearance{Color: "#FEDC20"}},
		Enabled: true,
	})
	if err != nil || w.Appearance.Color != "#fedc20" {
		t.Fatalf("自定义颜色修改后：%+v %v", w, err)
	}
	var aiRec string
	if err := env.DB.NewRaw(`SELECT COALESCE(settings->'ai_reception'->>'mode', '') FROM channels WHERE id = ?`, alpha.widget.ID).Scan(ctx, &aiRec); err != nil || aiRec != "ai_auto" {
		t.Fatalf("widget Update 不应覆盖 ai_reception：mode=%q err=%v", aiRec, err)
	}
	cfg, err = NewGetConfig(env.DB, env.Files).Handle(alpha.in(t, alpha.widget.ID))
	if err != nil || cfg.Appearance.Color != "#fedc20" {
		t.Fatalf("自定义颜色公开设置：%+v %v", cfg, err)
	}
	for _, bad := range []Color{"green", "invalid", "#fff", "#gggggg", "fedc20"} {
		if _, err := NewCreate(env.DB, env.Crypt).Handle(ctx, alpha.system, Changes{Name: "x", Appearance: Appearance{Color: bad}}); !errors.Is(err, ErrInvalidColor) {
			t.Errorf("非法主题色 %q 新建：%v", bad, err)
		}
		if _, err := NewUpdate(env.DB).Handle(ctx, alpha.system, alpha.widget.ID, UpdateBody{Changes: Changes{Name: "官网", Appearance: Appearance{Color: bad}}, Enabled: true}); !errors.Is(err, ErrInvalidColor) {
			t.Errorf("非法主题色 %q 修改：%v", bad, err)
		}
	}
}

// TestSingleConversationMode 检查聊天插件客户连续发消息始终归入同一活跃会话。
func TestSingleConversationMode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := apptest.New(t)
	f := setup(t, env, "alpha")

	hub := broadcast.New(broadcasttest.NewBackend())
	t.Cleanup(func() { _ = hub.Close() })
	registry := channel.Registry{channel.Widget: NewConnector(hub)}
	down := conversation.Downstream{Hub: hub, Roles: env.Roles, ContactPush: Push(hub)}
	send := NewSendMessage(env.DB, conversation.NewReceive(env.DB, registry, down))
	stream := conversation.NewContactStream(env.DB)

	_, visitor := f.session(t, SessionBody{})
	in := f.in(t, f.widget.ID)

	first, err := send.Handle(in, visitor, MessageBody{Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := send.Handle(in, visitor, MessageBody{Text: "second"})
	if err != nil {
		t.Fatal(err)
	}
	if second.ConversationID != first.ConversationID {
		t.Fatalf("单活跃会话应复用同一会话：first=%s second=%s", first.ConversationID, second.ConversationID)
	}
	tl, err := stream.Handle(ctx, visitor, f.widget.ID, "", "", 50)
	if err != nil || len(tl.Items) != 2 || len(tl.Conversations) != 1 {
		t.Fatalf("连续时间线：%+v %v", tl, err)
	}
}

// TestRating 检查客户评价：打开的会话不能评价；坐席关闭会话时推送给客户，客户看到已关闭、还没有评价；评价后
// 成员看到分数，时间线中有只有成员可见的系统事件，同一次关闭不能再评价；客户再发消息重新打开、坐席再关闭后可以再评价。
// 稍后处理的会话对客户显示为打开。
func TestRating(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := apptest.New(t)
	f := setup(t, env, "alpha")
	hub := broadcast.New(broadcasttest.NewBackend())
	t.Cleanup(func() { _ = hub.Close() })
	registry := channel.Registry{channel.Widget: NewConnector(hub)}
	down := conversation.Downstream{Hub: hub, Roles: env.Roles, ContactPush: Push(hub)}
	send := NewSendMessage(env.DB, conversation.NewReceive(env.DB, registry, down))
	rate := conversation.NewRateByContact(env.DB, down)
	stream := conversation.NewContactStream(env.DB)

	_, visitor := f.session(t, SessionBody{})
	in := f.in(t, f.widget.ID)
	pubs := hub.Subscribe(Channel(f.widget.ID, visitor.ID))
	defer pubs.Close()
	broadcasttest.Ready(t, hub)
	expectPush := func(step string) {
		t.Helper()
		var ev push.Event
		if err := json.Unmarshal(broadcasttest.Receive(t, pubs).Data, &ev); err != nil || ev.Type != push.Conversation {
			t.Fatalf("%s：推送 %+v %v", step, ev, err)
		}
	}

	sent, err := send.Handle(in, visitor, MessageBody{Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	expectPush("客户自己发的消息")
	if _, err := rate.Handle(ctx, visitor, f.widget.ID, sent.ConversationID, 5, ""); !errors.Is(err, conversation.ErrNotClosed) {
		t.Fatalf("评价打开的会话：%v", err)
	}

	// 稍后处理对客户显示为打开，状态变了也推送
	if _, err := conversation.NewSnooze(env.DB, down).Handle(ctx, f.agent, sent.ConversationID, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	expectPush("稍后处理")
	if tl, err := stream.Handle(ctx, visitor, f.widget.ID, "", "", 10); err != nil || tl.LatestConversation == nil || tl.LatestConversation.Status != conversation.Open {
		t.Fatalf("稍后处理的会话：%+v %v", tl, err)
	}

	// 关闭：推送给客户；还没有发出评价邀请时不能评价，系统发出评价邀请后推送给客户，客户看到可以评价
	if _, err := conversation.NewClose(env.DB, down).Handle(ctx, f.agent, sent.ConversationID); err != nil {
		t.Fatal(err)
	}
	expectPush("关闭")
	if tl, err := stream.Handle(ctx, visitor, f.widget.ID, "", "", 10); err != nil || tl.LatestConversation == nil || tl.LatestConversation.Status != conversation.Closed || tl.LatestConversation.RatingRequested || tl.LatestConversation.Rating != nil {
		t.Fatalf("关闭后、未邀请前：%+v %v", tl, err)
	}
	if _, err := rate.Handle(ctx, visitor, f.widget.ID, sent.ConversationID, 5, ""); !errors.Is(err, conversation.ErrRatingNotRequested) {
		t.Fatalf("未邀请时评价：%v", err)
	}
	reqRating := conversation.NewRequestRating(env.DB, down)
	if ok, err := reqRating.Handle(ctx, f.system, sent.ConversationID); err != nil || !ok {
		t.Fatalf("发出评价邀请：%v %v", ok, err)
	}
	expectPush("邀请评价")
	if tl, err := stream.Handle(ctx, visitor, f.widget.ID, "", "", 10); err != nil || tl.LatestConversation == nil || tl.LatestConversation.Status != conversation.Closed || !tl.LatestConversation.RatingRequested || tl.LatestConversation.Rating != nil {
		t.Fatalf("邀请评价后：%+v %v", tl, err)
	}
	rated, err := rate.Handle(ctx, visitor, f.widget.ID, sent.ConversationID, 4, "挺快的")
	if err != nil || rated.Rating == nil || rated.Rating.Score != 4 || rated.Rating.Comment != "挺快的" {
		t.Fatalf("评价：%+v %v", rated, err)
	}
	if _, err := rate.Handle(ctx, visitor, f.widget.ID, sent.ConversationID, 5, ""); !errors.Is(err, conversation.ErrAlreadyRated) {
		t.Fatalf("再评价一次：%v", err)
	}
	member, err := conversation.NewGet(env.DB).Handle(ctx, f.agent, sent.ConversationID)
	if err != nil || member.Rating == nil || member.Rating.Score != 4 {
		t.Fatalf("成员看到的评价：%+v %v", member, err)
	}
	items, err := conversation.NewTimeline(env.DB).Handle(ctx, f.agent, sent.ConversationID, 0, 100)
	if err != nil || items[len(items)-1].Content.Event != "conversation.rated" || items[len(items)-1].Visibility != conversation.MembersOnly {
		t.Fatalf("时间线：%+v %v", items, err)
	}
	if theirs, err := stream.Handle(ctx, visitor, f.widget.ID, "", "", 100); err != nil || len(theirs.Items) != 1 {
		t.Fatalf("客户看到的时间线：%+v %v", theirs, err)
	}

	// 客户再发消息重新打开，坐席再关闭并邀请评价后可以再评价
	if _, err := send.Handle(in, visitor, MessageBody{Text: "one more thing"}); err != nil {
		t.Fatal(err)
	}
	expectPush("重新打开")
	if tl, err := stream.Handle(ctx, visitor, f.widget.ID, "", "", 10); err != nil || tl.LatestConversation == nil || tl.LatestConversation.Status != conversation.Open || tl.LatestConversation.RatingRequested || tl.LatestConversation.Rating != nil {
		t.Fatalf("重新打开后：%+v %v", tl, err)
	}
	if _, err := conversation.NewClose(env.DB, down).Handle(ctx, f.agent, sent.ConversationID); err != nil {
		t.Fatal(err)
	}
	expectPush("再关闭")
	if ok, err := reqRating.Handle(ctx, f.system, sent.ConversationID); err != nil || !ok {
		t.Fatalf("再次邀请评价：%v %v", ok, err)
	}
	expectPush("再次邀请评价")
	if again, err := rate.Handle(ctx, visitor, f.widget.ID, sent.ConversationID, 5, ""); err != nil || again.Rating.Score != 5 {
		t.Fatalf("再关闭后评价：%+v %v", again, err)
	}
}

// TestFrameAncestors 检查允许嵌入的网站：整理成小写的 scheme://host，去掉重复的，写得不对时报错；聊天窗口页面的
// frame-ancestors 按它生成，没有设置时是 *，聊天插件不存在或停用时是 'none'。
func TestFrameAncestors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := apptest.New(t)
	f := setup(t, env, "alpha")

	if got, err := FrameAncestors(ctx, env.DB, f.widget.ID); err != nil || got != "*" {
		t.Fatalf("没有设置时：%q %v", got, err)
	}
	for _, bad := range []string{"shop.example.com", "ftp://shop.example.com", "https://shop.example.com/path", "https://shop.example.com?a=1", "https://"} {
		_, err := NewUpdate(env.DB).Handle(ctx, f.system, f.widget.ID, UpdateBody{Changes: Changes{Name: "官网", AllowedOrigins: []string{bad}}, Enabled: true})
		if !errors.Is(err, ErrInvalidOrigin) {
			t.Errorf("%q：%v", bad, err)
		}
	}
	w, err := NewUpdate(env.DB).Handle(ctx, f.system, f.widget.ID, UpdateBody{
		Changes: Changes{Name: "官网", AllowedOrigins: []string{"https://Shop.Example.com/", " https://shop.example.com", "http://localhost:3000"}}, Enabled: true,
	})
	if err != nil || len(w.AllowedOrigins) != 2 || w.AllowedOrigins[0] != "https://shop.example.com" || w.AllowedOrigins[1] != "http://localhost:3000" {
		t.Fatalf("整理后：%+v %v", w, err)
	}
	if got, err := FrameAncestors(ctx, env.DB, f.widget.ID); err != nil || got != "https://shop.example.com http://localhost:3000" {
		t.Fatalf("设置后：%q %v", got, err)
	}
	for name, id := range map[string]string{"不是 UUID": "x", "不存在": database.NewID()} {
		if got, err := FrameAncestors(ctx, env.DB, id); err != nil || got != "'none'" {
			t.Errorf("%s：%q %v", name, got, err)
		}
	}
	if _, err := NewUpdate(env.DB).Handle(ctx, f.system, f.widget.ID, UpdateBody{Changes: Changes{Name: "官网"}, Enabled: false}); err != nil {
		t.Fatal(err)
	}
	if got, err := FrameAncestors(ctx, env.DB, f.widget.ID); err != nil || got != "'none'" {
		t.Fatalf("停用后：%q %v", got, err)
	}
}

// TestUserTokenCommand 检查 dev user-token 签名的用户身份能建立用户的会话。
func TestUserTokenCommand(t *testing.T) {
	t.Parallel()
	env := apptest.New(t)
	f := setup(t, env, "alpha")
	cmd := UserTokenCommand(env.DB, env.Crypt)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--tenant", "alpha", "--sub", "u-7", "--name", "Priya"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	s, _ := f.session(t, SessionBody{UserToken: strings.TrimSpace(out.String())})
	if !s.Contact.Verified || s.Contact.Name != "Priya" {
		t.Fatalf("用户的会话：%+v", s)
	}
}

// TestLeadMergeOnLogin 检查线索在聊天插件中发起会话并积累备注/来源页面后登录：会话、时间线和资料全部合并到用户，
// 成员收到会话刷新推送，用户登录后立即看到之前的会话，重复带旧访客编号登录幂等。
func TestLeadMergeOnLogin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := apptest.New(t)
	f := setup(t, env, "alpha")
	hub := broadcast.New(broadcasttest.NewBackend())
	t.Cleanup(func() { _ = hub.Close() })
	registry := channel.Registry{channel.Widget: NewConnector(hub)}
	down := conversation.Downstream{Hub: hub, Roles: env.Roles, ContactPush: Push(hub)}
	send := NewSendMessage(env.DB, conversation.NewReceive(env.DB, registry, down))

	// 访客打开聊天窗口，带上来源页面和时区，发起会话
	leadSession, lead := f.sessionWithDown(t, SessionBody{TimeZone: "Asia/Shanghai", Referrer: "https://shop.example.com/pricing"}, down)
	in := f.in(t, f.widget.ID)
	sent, err := send.Handle(in, lead, MessageBody{Text: "hello before login", ClientID: "pre-1"})
	if err != nil {
		t.Fatal(err)
	}
	// 成员在线索上写了备注和所在地
	note := "潜在大客户"
	loc := "上海"
	if _, err := contact.NewUpdate(env.DB, env.Roles).Handle(ctx, f.agent, lead.ID, contact.UpdateBody{Notes: &note, Location: &loc}); err != nil {
		t.Fatal(err)
	}

	// 订阅坐席的实时推送：线索登录后，受影响的会话应当推送刷新
	memberPubs := hub.Subscribe(push.Channel(f.system.Tenant, f.agent.ID))
	defer memberPubs.Close()
	broadcasttest.Ready(t, hub)

	inst, err := NewGetInstallation(env.DB, env.Crypt, "").Handle(ctx, f.system, f.widget.ID)
	if err != nil {
		t.Fatal(err)
	}
	exp := jwt.NewNumericDate(time.Now().Add(time.Hour))
	token := sign(t, inst.IdentitySecret, userClaims{
		RegisteredClaims: jwt.RegisteredClaims{Subject: "u-99", ExpiresAt: exp},
		Name:             "Li Ming", Email: "liming@example.com",
	}, jwt.SigningMethodHS256)

	userSession, user := f.sessionWithDown(t, SessionBody{VisitorID: leadSession.VisitorID, UserToken: token}, down)
	if !userSession.Contact.Verified || userSession.VisitorID != "" {
		t.Fatalf("登录后：%+v", userSession)
	}
	// 成员收到会话刷新推送
	var ev push.Event
	if err := json.Unmarshal(broadcasttest.Receive(t, memberPubs).Data, &ev); err != nil || ev.Type != push.Conversation || ev.ID != sent.ConversationID {
		t.Fatalf("合并后推送：%+v %v", ev, err)
	}
	// 用户登录后能直接看到合并过来的会话消息，并且可以继续发消息
	tl, err := conversation.NewContactStream(env.DB).Handle(ctx, user, f.widget.ID, "", "", 50)
	if err != nil || tl.LatestConversation == nil || tl.LatestConversation.ID != sent.ConversationID || len(tl.Items) != 1 {
		t.Fatalf("用户看到的连续时间线：%+v %v", tl, err)
	}
	if _, err := send.Handle(in, user, MessageBody{Text: "after login"}); err != nil {
		t.Fatalf("用户继续发消息：%v", err)
	}
	// 线索原记录已删，资料已回填到用户
	if _, err := contact.NewGet(env.DB).Handle(ctx, f.agent, lead.ID); !errors.Is(err, contact.ErrNotFound) {
		t.Errorf("原线索应当已删除：%v", err)
	}
	detail, err := contact.NewGet(env.DB).Handle(ctx, f.agent, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Name != "Li Ming" || detail.Email != "liming@example.com" || detail.Notes != "潜在大客户" ||
		detail.Location != "上海" || detail.TimeZone != "Asia/Shanghai" || detail.Referrer != "https://shop.example.com/pricing" ||
		detail.ConversationCount != 1 || len(detail.Identities) != 1 || detail.Identities[0].ExternalID != "user:u-99" {
		t.Fatalf("合并后的用户资料：%+v", detail)
	}
	// 再次带着旧 VisitorID 和 UserToken 登录是幂等的
	again, _ := f.sessionWithDown(t, SessionBody{VisitorID: leadSession.VisitorID, UserToken: token}, down)
	if again.Contact.ID != user.ID {
		t.Fatalf("重复登录：%v != %v", again.Contact.ID, user.ID)
	}
}
