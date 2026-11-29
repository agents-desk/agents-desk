package contact_test

import (
	"context"
	"errors"
	"testing"

	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/page"

	"agents-desk/internal/apptest"
	"agents-desk/internal/auth"
	"agents-desk/internal/channel"
	"agents-desk/internal/contact"
	"agents-desk/internal/member"
	"agents-desk/internal/role"
)

// TestContactOwnersLifecycleAndIsolation 验证商务联系人显式归属的全生命周期：
//   - 策略 A：两位商务成员各自的个人商务渠道收到同一外部标识时，各自建档并自动归属于对应成员；
//   - 公共商务渠道进线联系人初始无归属（unassigned），手动分配后归属成员立即可见；
//   - 列表与概览支持按 owner_member_id（me / unassigned / 成员 ID）筛选与统计 my_partners；
//   - 合并两个归属不同成员的联系人后保留双归属（目标主负责人优先），非管理员详情仅返回自身可见渠道身份；
//   - SetOwners 支持增删与切换主负责人，并拦截跨工作区成员与跨工作区联系人；
//   - 成员离开工作区时 OnMemberRemoved 清理其归属并自动晋升剩余归属成员为主负责人。
func TestContactOwnersLifecycleAndIsolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := apptest.New(t)
	alpha := setupWorkspace(t, env, "alpha")
	beta := setupWorkspace(t, env, "beta")

	adminSub := identity.Subject{
		Type:        member.Type,
		ID:          alpha.agent.ID,
		Tenant:      alpha.tenant,
		Permissions: auth.WithBase(auth.RolePermissions(auth.ScopeAll, auth.TenantPermissions.Values())),
	}
	betaAdmin := identity.Subject{
		Type:        member.Type,
		ID:          beta.agent.ID,
		Tenant:      beta.tenant,
		Permissions: auth.WithBase(auth.RolePermissions(auth.ScopeAll, auth.TenantPermissions.Values())),
	}

	bdRole, err := role.NewCreate(env.DB, env.Roles).Handle(ctx, adminSub, role.Params{
		Name:              "商务专员",
		ConversationScope: auth.ScopeAssigned,
		Permissions:       []auth.TenantPermission{auth.TenantPermission(auth.ContactsUpdate)},
	})
	if err != nil {
		t.Fatal(err)
	}
	addMember := member.NewAdd(env.DB, env.Roles, env.MemberLogins, nil)
	bd1, err := addMember.Handle(ctx, adminSub, member.AddParams{
		Email: "bd1@alpha.example.com", Name: "商务小张", Password: "password", RoleID: bdRole.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	bd2, err := addMember.Handle(ctx, adminSub, member.AddParams{
		Email: "bd2@alpha.example.com", Name: "商务老李", Password: "password", RoleID: bdRole.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	bd1Sub := identity.Subject{
		Type:        member.Type,
		ID:          bd1.ID,
		Tenant:      alpha.tenant,
		Permissions: auth.WithBase(auth.RolePermissions(auth.ScopeAssigned, []auth.TenantPermission{auth.TenantPermission(auth.ContactsUpdate)})),
	}
	bd2Sub := identity.Subject{
		Type:        member.Type,
		ID:          bd2.ID,
		Tenant:      alpha.tenant,
		Permissions: auth.WithBase(auth.RolePermissions(auth.ScopeAssigned, []auth.TenantPermission{auth.TenantPermission(auth.ContactsUpdate)})),
	}

	// 为小张、老李各建一条个人商务渠道，再建一条公共商务 Bot 渠道
	now := database.Now()
	chBD1 := &channel.Channel{
		ID: database.NewID(), TenantID: alpha.tenant, Kind: channel.TelegramAccount, Audience: channel.AudiencePartner,
		Name: "小张的 TG", Settings: map[string]any{}, OwnerMemberID: &bd1.ID, Enabled: true,
	}
	chBD2 := &channel.Channel{
		ID: database.NewID(), TenantID: alpha.tenant, Kind: channel.TelegramAccount, Audience: channel.AudiencePartner,
		Name: "老李的 TG", Settings: map[string]any{}, OwnerMemberID: &bd2.ID, Enabled: true,
	}
	chPublicPartner := &channel.Channel{
		ID: database.NewID(), TenantID: alpha.tenant, Kind: channel.Telegram, Audience: channel.AudiencePartner,
		Name: "官方商务 Bot", Settings: map[string]any{}, Enabled: true,
	}
	for _, ch := range []*channel.Channel{chBD1, chBD2, chPublicPartner} {
		ch.CreatedAt, ch.UpdatedAt = now, now
		if _, err := env.DB.NewInsert().Model(ch).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}

	// 策略 A：同一外部 tg:user:777 分别通过小张和老李的个人渠道进线，各自建档并自动归属于对应成员
	var cBD1, cBD2, cPublic *contact.Contact
	if err := database.RunInTx(ctx, env.DB, nil, func(ctx context.Context, tx database.Tx) error {
		var err error
		if cBD1, _, err = contact.ResolveIdentity(ctx, tx, alpha.tenant, chBD1.ID, "tg:user:777", contact.Profile{Name: "王总（小张）"}); err != nil {
			return err
		}
		if cBD2, _, err = contact.ResolveIdentity(ctx, tx, alpha.tenant, chBD2.ID, "tg:user:777", contact.Profile{Name: "王总（老李）"}); err != nil {
			return err
		}
		if cPublic, _, err = contact.ResolveIdentity(ctx, tx, alpha.tenant, chPublicPartner.ID, "tg:user:888", contact.Profile{Name: "公共商务线索"}); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if cBD1.ID == cBD2.ID {
		t.Fatalf("策略 A 下不同个人商务渠道应各自建档，实际共享了 %s", cBD1.ID)
	}

	listAct := contact.NewList(env.DB)
	getAct := contact.NewGet(env.DB)
	sumAct := contact.NewGetSummary(env.DB)
	setOwners := contact.NewSetOwners(env.DB, env.Roles)

	// 1. 普通成员隔离与概览统计
	bd1Sum, err := sumAct.Handle(ctx, bd1Sub)
	if err != nil || bd1Sum.Partners != 1 || bd1Sum.MyPartners != 1 {
		t.Fatalf("小张应仅看到自己 1 位商务联系人：%+v err=%v", bd1Sum, err)
	}
	if _, err := getAct.Handle(ctx, bd1Sub, cBD2.ID); !errors.Is(err, contact.ErrNotFound) {
		t.Fatalf("小张不应看到老李的商务联系人，实际 err=%v", err)
	}
	if _, err := getAct.Handle(ctx, bd1Sub, cPublic.ID); !errors.Is(err, contact.ErrNotFound) {
		t.Fatalf("小张不应看到未分配的公共商务联系人，实际 err=%v", err)
	}

	// 2. 管理员（ScopeAll）与普通成员一样受私域商务边界隔离：看不到小张和老李独享的私域商务联系人与个人渠道，
	//    但能看到公共商务渠道进来的未分配商务联系人；系统主体可查全租户概览与列表
	sysSub := identity.Subject{Type: identity.System, ID: "test", Tenant: alpha.tenant}
	adminSum, err := sumAct.Handle(ctx, adminSub)
	if err != nil || adminSum.Partners != 1 || adminSum.MyPartners != 0 {
		t.Fatalf("管理员应仅看到 1 位公共商务联系人且 my_partners=0：%+v err=%v", adminSum, err)
	}
	for _, ch := range adminSum.Channels {
		if ch.ID == chBD1.ID || ch.ID == chBD2.ID {
			t.Fatalf("管理员渠道筛选不应暴露其他成员的个人商务渠道：%s", ch.ID)
		}
	}
	if _, err := getAct.Handle(ctx, adminSub, cBD1.ID); !errors.Is(err, contact.ErrNotFound) {
		t.Fatalf("管理员不应直接读取小张独享的私域商务联系人，实际 err=%v", err)
	}
	unassigned, err := listAct.Handle(ctx, adminSub, &contact.ListInput{
		CursorParams:  page.CursorParams{PerPage: 20},
		Audience:      channel.AudiencePartner,
		OwnerMemberID: contact.OwnerFilterUnassigned,
	})
	if err != nil || len(unassigned.Items) != 1 || unassigned.Items[0].ID != cPublic.ID || len(unassigned.Items[0].Owners) != 0 {
		t.Fatalf("unassigned 筛选应仅命中公共商务联系人：%+v err=%v", unassigned, err)
	}
	byBD1, err := listAct.Handle(ctx, sysSub, &contact.ListInput{
		CursorParams:  page.CursorParams{PerPage: 20},
		Audience:      channel.AudiencePartner,
		OwnerMemberID: bd1.ID,
	})
	if err != nil || len(byBD1.Items) != 1 || byBD1.Items[0].ID != cBD1.ID || len(byBD1.Items[0].Owners) != 1 || byBD1.Items[0].Owners[0].ID != bd1.ID || !byBD1.Items[0].Owners[0].IsPrimary {
		t.Fatalf("按小张筛选结果异常：%+v err=%v", byBD1, err)
	}
	meBD2, err := listAct.Handle(ctx, bd2Sub, &contact.ListInput{
		CursorParams:  page.CursorParams{PerPage: 20},
		Audience:      channel.AudiencePartner,
		OwnerMemberID: contact.OwnerFilterMe,
	})
	if err != nil || len(meBD2.Items) != 1 || meBD2.Items[0].ID != cBD2.ID {
		t.Fatalf("老李按 me 筛选应命中自己的商务联系人：%+v err=%v", meBD2, err)
	}

	// 3. 公共商务联系人通过 SetOwners 手动指派给小张后，小张立即可见（管理员因该联系人挂在公共渠道上仍可见）；跨工作区成员/联系人被拦截
	if _, err := setOwners.Handle(ctx, adminSub, cPublic.ID, contact.SetOwnersBody{
		MemberIDs: []string{beta.agent.ID},
	}); !errors.Is(err, contact.ErrInvalidOwner) {
		t.Fatalf("指派别的工作区成员应返回 ErrInvalidOwner，实际 %v", err)
	}
	if _, err := setOwners.Handle(ctx, betaAdmin, cPublic.ID, contact.SetOwnersBody{
		MemberIDs: []string{beta.agent.ID},
	}); !errors.Is(err, contact.ErrNotFound) {
		t.Fatalf("跨工作区设置联系人归属应返回 ErrNotFound，实际 %v", err)
	}
	assignedPub, err := setOwners.Handle(ctx, adminSub, cPublic.ID, contact.SetOwnersBody{
		MemberIDs: []string{bd1.ID},
	})
	if err != nil || len(assignedPub.Owners) != 1 || assignedPub.Owners[0].ID != bd1.ID || !assignedPub.Owners[0].IsPrimary {
		t.Fatalf("手动指派公共商务联系人失败：%+v err=%v", assignedPub, err)
	}
	if _, err := getAct.Handle(ctx, bd1Sub, cPublic.ID); err != nil {
		t.Fatalf("手动指派后小张应立即能查看公共商务联系人：%v", err)
	}
	adminByBD1, err := listAct.Handle(ctx, adminSub, &contact.ListInput{
		CursorParams:  page.CursorParams{PerPage: 20},
		Audience:      channel.AudiencePartner,
		OwnerMemberID: bd1.ID,
	})
	if err != nil || len(adminByBD1.Items) != 1 || adminByBD1.Items[0].ID != cPublic.ID {
		t.Fatalf("管理员按小张筛选应仅命中公共商务联系人，不暴露小张的私域商务联系人：%+v err=%v", adminByBD1, err)
	}

	// 4. 管理员无权越权合并自己不可见的他人私域联系人；系统主体合并两个归属不同成员的商务联系人后，
	//    保留双归属（小张主负责人、老李共同归属），且双方各自详情仅返回自己可见渠道身份
	if _, err := contact.NewMerge(env.DB).Handle(ctx, adminSub, cBD1.ID, contact.MergeBody{SourceID: cBD2.ID}); !errors.Is(err, contact.ErrNotFound) {
		t.Fatalf("管理员不应能越权合并他人私域商务联系人，实际 err=%v", err)
	}
	merged, err := contact.NewMerge(env.DB).Handle(ctx, sysSub, cBD1.ID, contact.MergeBody{SourceID: cBD2.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(merged.Owners) != 2 || merged.Owners[0].ID != bd1.ID || !merged.Owners[0].IsPrimary || merged.Owners[1].ID != bd2.ID || merged.Owners[1].IsPrimary {
		t.Fatalf("合并后应保留小张为主负责人、老李为共同归属：%+v", merged.Owners)
	}
	if len(merged.Identities) != 2 {
		t.Fatalf("系统主体合并后应看到 2 条渠道身份，实际 %+v", merged.Identities)
	}
	bd1Detail, err := getAct.Handle(ctx, bd1Sub, merged.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(bd1Detail.Identities) != 1 || bd1Detail.Identities[0].Channel.ID != chBD1.ID {
		t.Fatalf("小张查看合并后联系人详情不应泄露老李的个人商务渠道身份，实际 %+v", bd1Detail.Identities)
	}
	bd2Detail, err := getAct.Handle(ctx, bd2Sub, merged.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(bd2Detail.Identities) != 1 || bd2Detail.Identities[0].Channel.ID != chBD2.ID {
		t.Fatalf("老李查看合并后联系人详情应仅见自己的个人商务渠道身份，实际 %+v", bd2Detail.Identities)
	}

	// 5. 切换主负责人为老李，并验证 OnMemberRemoved 移出主负责人后自动晋升剩余归属成员
	switched, err := setOwners.Handle(ctx, bd1Sub, merged.ID, contact.SetOwnersBody{
		MemberIDs:       []string{bd1.ID, bd2.ID},
		PrimaryMemberID: bd2.ID,
	})
	if err != nil || len(switched.Owners) != 2 || switched.Owners[0].ID != bd2.ID || !switched.Owners[0].IsPrimary {
		t.Fatalf("切换主负责人为老李失败：%+v err=%v", switched, err)
	}
	if err := database.RunInTx(ctx, env.DB, nil, func(ctx context.Context, tx database.Tx) error {
		return contact.OnMemberRemoved(ctx, tx, alpha.tenant, bd2.ID)
	}); err != nil {
		t.Fatal(err)
	}
	afterLeave, err := getAct.Handle(ctx, bd1Sub, merged.ID)
	if err != nil || len(afterLeave.Owners) != 1 || afterLeave.Owners[0].ID != bd1.ID || !afterLeave.Owners[0].IsPrimary {
		t.Fatalf("主负责人离职清理后应自动晋升小张为主负责人：%+v err=%v", afterLeave, err)
	}

	// 6. 匿名化存在历史外部商务聊天的私域商务联系人：清空 contact_owners、从 my_partners 扣除且不泄露给 ScopeAll 管理员
	chatConvID := database.NewID()
	if _, err := env.DB.NewRaw(
		`INSERT INTO conversations (id, created_at, updated_at, tenant_id, kind, audience, channel_id, contact_id, handling_mode, status, priority, language, opened_at, last_message_at, attributes)
		 VALUES (?, ?, ?, ?, 'chat', 'partner', ?, ?, 'human', 'open', 'normal', '', ?, ?, '{}'::jsonb)`,
		chatConvID, now, now, alpha.tenant, chBD1.ID, merged.ID, now, now,
	).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := env.DB.NewRaw(
		`INSERT INTO conversation_participants (id, created_at, updated_at, conversation_id, participant_type, participant_id)
		 VALUES (?, ?, ?, ?, 'member', ?)`,
		database.NewID(), now, now, chatConvID, bd1.ID,
	).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	delRes, err := contact.NewDelete(env.DB, nil).Handle(ctx, bd1Sub, merged.ID)
	if err != nil || delRes.Mode != "anonymized" {
		t.Fatalf("有历史商务聊天的联系人应执行匿名化：%+v err=%v", delRes, err)
	}
	var remainingOwners int
	if err := env.DB.NewRaw(`SELECT count(*) FROM contact_owners WHERE tenant_id = ? AND contact_id = ?`, alpha.tenant, merged.ID).Scan(ctx, &remainingOwners); err != nil {
		t.Fatal(err)
	}
	if remainingOwners != 0 {
		t.Fatalf("匿名化后应清空 contact_owners，实际残留 %d", remainingOwners)
	}
	if _, err := getAct.Handle(ctx, adminSub, merged.ID); !errors.Is(err, contact.ErrNotFound) {
		t.Fatalf("已匿名化的他人私域商务联系人不应泄露给 ScopeAll 管理员，实际 err=%v", err)
	}
}
