package conversation_test

import (
	"context"
	"testing"
	"time"

	"github.com/cockroachdb/errors"

	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/broadcast/broadcasttest"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/apptest"
	"agents-desk/internal/auth"
	"agents-desk/internal/conversation"
	"agents-desk/internal/member"
	"agents-desk/internal/tenant"
)

// TestInternalGroupOwnerGovernance 验证内部群聊的单一群主权限边界、手动转让、退群顺延/指定接任、
// 主动解散、空群自动解散（含残留机器人清理）以及跨工作区隔离。
func TestInternalGroupOwnerGovernance(t *testing.T) {
	t.Parallel()
	env := apptest.New(t)
	ctx := context.Background()
	hub := broadcast.New(broadcasttest.NewBackend())
	t.Cleanup(func() { _ = hub.Close() })
	down := conversation.Downstream{Hub: hub, Roles: env.Roles}

	tn, err := tenant.NewCreate(env.DB, env.Roles, env.MemberLogins, tenant.Addresses{}).Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "alpha", Slug: "alpha", OwnerEmail: "owner@alpha.com", OwnerName: "主管理员", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	otherTn, err := tenant.NewCreate(env.DB, env.Roles, env.MemberLogins, tenant.Addresses{}).Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "beta", Slug: "beta", OwnerEmail: "owner@beta.com", OwnerName: "别家管理员", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}

	sys := identity.Subject{Type: identity.System, ID: "test", Tenant: tn.ID}
	agentRole, err := env.Roles.RoleByCode(ctx, "agent", tn.ID)
	if err != nil {
		t.Fatal(err)
	}
	addMember := member.NewAdd(env.DB, env.Roles, env.MemberLogins, env.Files)
	alice, err := addMember.Handle(ctx, sys, member.AddParams{Email: "alice@alpha.com", Name: "Alice", Password: "password", RoleID: agentRole.ID})
	if err != nil {
		t.Fatal(err)
	}
	bob, err := addMember.Handle(ctx, sys, member.AddParams{Email: "bob@alpha.com", Name: "Bob", Password: "password", RoleID: agentRole.ID})
	if err != nil {
		t.Fatal(err)
	}
	carol, err := addMember.Handle(ctx, sys, member.AddParams{Email: "carol@alpha.com", Name: "Carol", Password: "password", RoleID: agentRole.ID})
	if err != nil {
		t.Fatal(err)
	}

	subOwner := identity.Subject{Type: member.Type, ID: tn.OwnerID, Tenant: tn.ID, Permissions: auth.WithBase(auth.Owner.Permissions)}
	subAlice := identity.Subject{Type: member.Type, ID: alice.ID, Tenant: tn.ID, Permissions: auth.WithBase(agentRole.Permissions)}
	subBob := identity.Subject{Type: member.Type, ID: bob.ID, Tenant: tn.ID, Permissions: auth.WithBase(agentRole.Permissions)}
	subCarol := identity.Subject{Type: member.Type, ID: carol.ID, Tenant: tn.ID, Permissions: auth.WithBase(agentRole.Permissions)}
	subOther := identity.Subject{Type: member.Type, ID: otherTn.OwnerID, Tenant: otherTn.ID, Permissions: auth.WithBase(auth.Owner.Permissions)}

	createGroup := conversation.NewCreateGroupChat(env.DB, down)
	getChat := conversation.NewGetChat(env.DB, env.Files)
	updateChat := conversation.NewUpdateChat(env.DB, down)
	addParts := conversation.NewAddChatParticipants(env.DB, down)
	removePart := conversation.NewRemoveChatParticipant(env.DB, down)
	leaveChat := conversation.NewLeaveChat(env.DB, down)
	transferOwner := conversation.NewTransferChatOwner(env.DB, down)
	disbandChat := conversation.NewDisbandChat(env.DB, down)
	sendMsg := conversation.NewSendChatMessage(env.DB, down)

	// 1. 建群：创建者自动成为群主；普通成员可改名和拉人，但不可移出他人、转让群主或解散群聊
	grp, err := createGroup.Handle(ctx, subAlice, conversation.CreateGroupChatParams{
		Name:      "值班协同群",
		MemberIDs: []string{bob.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if grp.OwnerID == nil || *grp.OwnerID != alice.ID {
		t.Fatalf("建群后创建者应为群主：%+v", grp)
	}
	// 普通成员 Bob 可以改群名和邀请 Carol
	if _, err := updateChat.Handle(ctx, subBob, grp.ID, conversation.UpdateChatParams{Name: "支付值班群"}); err != nil {
		t.Fatalf("普通成员应可修改群名：%v", err)
	}
	if _, err := addParts.Handle(ctx, subBob, grp.ID, []string{carol.ID}); err != nil {
		t.Fatalf("普通成员应可邀请新成员：%v", err)
	}
	// 普通成员不能踢人、转让群主或解散群聊
	if _, err := removePart.Handle(ctx, subBob, grp.ID, conversation.MemberActor, carol.ID); !errors.Is(err, conversation.ErrChatOwnerRequired) {
		t.Fatalf("普通成员移出他人应返回 ErrChatOwnerRequired，实际：%v", err)
	}
	if _, err := transferOwner.Handle(ctx, subBob, grp.ID, carol.ID); !errors.Is(err, conversation.ErrChatOwnerRequired) {
		t.Fatalf("普通成员转让群主应返回 ErrChatOwnerRequired，实际：%v", err)
	}
	if err := disbandChat.Handle(ctx, subBob, grp.ID); !errors.Is(err, conversation.ErrChatOwnerRequired) {
		t.Fatalf("普通成员解散群聊应返回 ErrChatOwnerRequired，实际：%v", err)
	}
	// 跨工作区访问不到
	if _, err := transferOwner.Handle(ctx, subOther, grp.ID, otherTn.OwnerID); !errors.Is(err, conversation.ErrNotFound) {
		t.Fatalf("跨工作区转让群主应返回 ErrNotFound，实际：%v", err)
	}
	if err := disbandChat.Handle(ctx, subOther, grp.ID); !errors.Is(err, conversation.ErrNotFound) {
		t.Fatalf("跨工作区解散群聊应返回 ErrNotFound，实际：%v", err)
	}
	// 单聊拒绝转让与解散
	dm, err := conversation.NewCreateDirectChat(env.DB, down).Handle(ctx, subAlice, conversation.CreateDirectChatParams{ParticipantID: bob.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := transferOwner.Handle(ctx, subAlice, dm.ID, bob.ID); !errors.Is(err, conversation.ErrChatInternalGroupOnly) {
		t.Fatalf("单聊转让群主应返回 ErrChatInternalGroupOnly，实际：%v", err)
	}
	if err := disbandChat.Handle(ctx, subAlice, dm.ID); !errors.Is(err, conversation.ErrChatInternalGroupOnly) {
		t.Fatalf("单聊解散应返回 ErrChatInternalGroupOnly，实际：%v", err)
	}

	// 2. 群主转让：不能转给非本群成员；转让给 Bob 后 Bob 成为群主并获得管理权限
	if _, err := transferOwner.Handle(ctx, subAlice, grp.ID, tn.OwnerID); !errors.Is(err, conversation.ErrChatNotParticipant) {
		t.Fatalf("不能将群主转让给非本群成员：%v", err)
	}
	transferred, err := transferOwner.Handle(ctx, subAlice, grp.ID, bob.ID)
	if err != nil || transferred.OwnerID == nil || *transferred.OwnerID != bob.ID {
		t.Fatalf("转让群主失败：err=%v dto=%+v", err, transferred)
	}
	if _, err := removePart.Handle(ctx, subAlice, grp.ID, conversation.MemberActor, carol.ID); !errors.Is(err, conversation.ErrChatOwnerRequired) {
		t.Fatalf("转让后原群主不应再有踢人权限：%v", err)
	}
	// 新群主 Bob 可以踢出 Carol 再拉回来
	if _, err := removePart.Handle(ctx, subBob, grp.ID, conversation.MemberActor, carol.ID); err != nil {
		t.Fatalf("新群主应能移出成员：%v", err)
	}
	if _, err := addParts.Handle(ctx, subBob, grp.ID, []string{carol.ID}); err != nil {
		t.Fatalf("重新拉回 Carol 失败：%v", err)
	}

	// 3. 群主退群指定接任人：指定非群内成员失败且事务回滚；指定 Carol 成功交接给 Carol
	if err := leaveChat.Handle(ctx, subBob, grp.ID, conversation.LeaveChatBody{NextOwnerID: tn.OwnerID}); !errors.Is(err, conversation.ErrChatNotParticipant) {
		t.Fatalf("指定非本群成员为接任群主应返回 ErrChatNotParticipant，实际：%v", err)
	}
	if err := leaveChat.Handle(ctx, subBob, grp.ID, conversation.LeaveChatBody{NextOwnerID: bob.ID}); !errors.Is(err, conversation.ErrChatNotParticipant) {
		t.Fatalf("指定自己为接任群主应返回 ErrChatNotParticipant，实际：%v", err)
	}
	if err := leaveChat.Handle(ctx, subBob, grp.ID, conversation.LeaveChatBody{NextOwnerID: carol.ID}); err != nil {
		t.Fatalf("群主指定 Carol 接任后退群失败：%v", err)
	}
	afterBobLeft, err := getChat.Handle(ctx, subCarol, grp.ID)
	if err != nil || afterBobLeft.OwnerID == nil || *afterBobLeft.OwnerID != carol.ID {
		t.Fatalf("群主退群指定接任后，Carol 应为新群主：err=%v dto=%+v", err, afterBobLeft)
	}

	// 4. 群主直接退群（不指定接任人）：自动顺延给最早加入的活跃人类成员（跳过机器人）
	botID := database.NewID()
	botJoinedAt := database.Now().Add(-time.Hour)
	if _, err := env.DB.NewRaw(`INSERT INTO conversation_participants (id, created_at, updated_at, conversation_id, participant_type, participant_id)
		VALUES (?, ?, ?, ?, ?, ?)`, database.NewID(), botJoinedAt, botJoinedAt, grp.ID, conversation.BotActor, botID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := leaveChat.Handle(ctx, subCarol, grp.ID); err != nil {
		t.Fatalf("Carol 直接退群失败：%v", err)
	}
	afterCarolLeft, err := getChat.Handle(ctx, subAlice, grp.ID)
	if err != nil || afterCarolLeft.OwnerID == nil || *afterCarolLeft.OwnerID != alice.ID {
		t.Fatalf("Carol 退群后应跳过机器人自动顺延给 Alice：err=%v dto=%+v", err, afterCarolLeft)
	}

	// 5. 最后一位人类成员退群（即使群内还有机器人）：自动解散群聊、清理机器人并拒绝继续写入
	if err := leaveChat.Handle(ctx, subAlice, grp.ID); err != nil {
		t.Fatalf("最后一位成员 Alice 退群失败：%v", err)
	}
	if _, err := getChat.Handle(ctx, subAlice, grp.ID); !errors.Is(err, conversation.ErrNotFound) {
		t.Fatalf("退群后 Alice 不应再看到群聊：%v", err)
	}
	if _, err := getChat.Handle(ctx, subOwner, grp.ID); !errors.Is(err, conversation.ErrNotFound) {
		t.Fatalf("主管理员也不应看到已解散内部群聊：%v", err)
	}
	var dbState struct {
		OwnerID     *string    `bun:"owner_id"`
		DisbandedAt *time.Time `bun:"disbanded_at"`
	}
	if err := env.DB.NewRaw(`SELECT owner_id, disbanded_at FROM chats WHERE conversation_id = ?`, grp.ID).Scan(ctx, &dbState); err != nil {
		t.Fatal(err)
	}
	if dbState.OwnerID != nil || dbState.DisbandedAt == nil {
		t.Fatalf("空群自动解散状态异常：%+v", dbState)
	}
	var activeCount int
	if err := env.DB.NewRaw(`SELECT count(*) FROM conversation_participants WHERE conversation_id = ? AND left_at IS NULL`, grp.ID).Scan(ctx, &activeCount); err != nil {
		t.Fatal(err)
	}
	if activeCount != 0 {
		t.Fatalf("空群自动解散后不应残留任何活跃参与者（含机器人），实际 %d", activeCount)
	}
	if _, err := sendMsg.Handle(ctx, sys, grp.ID, conversation.SendChatMessageBody{Text: "hi"}); !errors.Is(err, conversation.ErrChatDisbanded) {
		t.Fatalf("已解散群聊发消息应返回 ErrChatDisbanded，实际：%v", err)
	}
	if _, err := updateChat.Handle(ctx, sys, grp.ID, conversation.UpdateChatParams{Name: "改名"}); !errors.Is(err, conversation.ErrChatDisbanded) {
		t.Fatalf("已解散群聊改名应返回 ErrChatDisbanded，实际：%v", err)
	}

	// 6. 群主主动解散群聊：所有成员被移出且不可见
	grp2, err := createGroup.Handle(ctx, subAlice, conversation.CreateGroupChatParams{
		Name:      "临时应急群",
		MemberIDs: []string{bob.ID, carol.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := disbandChat.Handle(ctx, subAlice, grp2.ID); err != nil {
		t.Fatalf("群主主动解散群聊失败：%v", err)
	}
	for _, sub := range []identity.Subject{subAlice, subBob, subCarol} {
		if _, err := getChat.Handle(ctx, sub, grp2.ID); !errors.Is(err, conversation.ErrNotFound) {
			t.Fatalf("解散后成员 %s 不应再看到群聊：%v", sub.ID, err)
		}
	}
	var disbandReason string
	if err := env.DB.NewRaw(`SELECT content->'data'->>'reason' FROM timeline_items
		WHERE conversation_id = ? AND content->>'event' = 'chat.disbanded' ORDER BY seq DESC LIMIT 1`, grp2.ID).Scan(ctx, &disbandReason); err != nil {
		t.Fatal(err)
	}
	if disbandReason != "manual" {
		t.Fatalf("主动解散事件原因应为 manual，实际 %q", disbandReason)
	}
}

// TestInternalGroupOwnerLeavesWorkspace 验证群主从工作区离职（OnMemberLeft）时的自动顺延与孤儿群自动解散。
func TestInternalGroupOwnerLeavesWorkspace(t *testing.T) {
	t.Parallel()
	env := apptest.New(t)
	ctx := context.Background()
	hub := broadcast.New(broadcasttest.NewBackend())
	t.Cleanup(func() { _ = hub.Close() })
	down := conversation.Downstream{Hub: hub, Roles: env.Roles}

	tn, err := tenant.NewCreate(env.DB, env.Roles, env.MemberLogins, tenant.Addresses{}).Handle(ctx, apptest.Admin, tenant.CreateParams{
		Name: "alpha", Slug: "alpha", OwnerEmail: "owner@alpha.com", OwnerName: "主管理员", OwnerPassword: "password",
	})
	if err != nil {
		t.Fatal(err)
	}
	sys := identity.Subject{Type: identity.System, ID: "test", Tenant: tn.ID}
	agentRole, err := env.Roles.RoleByCode(ctx, "agent", tn.ID)
	if err != nil {
		t.Fatal(err)
	}
	addMember := member.NewAdd(env.DB, env.Roles, env.MemberLogins, env.Files)
	alice, err := addMember.Handle(ctx, sys, member.AddParams{Email: "alice@alpha.com", Name: "Alice", Password: "password", RoleID: agentRole.ID})
	if err != nil {
		t.Fatal(err)
	}
	bob, err := addMember.Handle(ctx, sys, member.AddParams{Email: "bob@alpha.com", Name: "Bob", Password: "password", RoleID: agentRole.ID})
	if err != nil {
		t.Fatal(err)
	}
	subOwner := identity.Subject{Type: member.Type, ID: tn.OwnerID, Tenant: tn.ID, Permissions: auth.WithBase(auth.Owner.Permissions)}
	subAlice := identity.Subject{Type: member.Type, ID: alice.ID, Tenant: tn.ID, Permissions: auth.WithBase(agentRole.Permissions)}
	subBob := identity.Subject{Type: member.Type, ID: bob.ID, Tenant: tn.ID, Permissions: auth.WithBase(agentRole.Permissions)}

	createGroup := conversation.NewCreateGroupChat(env.DB, down)
	// 群 1：Alice 为群主，另有 Bob
	gHandover, err := createGroup.Handle(ctx, subAlice, conversation.CreateGroupChatParams{
		Name:      "交接测试群",
		MemberIDs: []string{bob.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	// 群 2：只有 Alice 一人
	gSolo, err := createGroup.Handle(ctx, subAlice, conversation.CreateGroupChatParams{
		Name: "单人测试群",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Alice 离职
	if err := member.NewRemove(env.DB, env.Roles, member.Hooks{Removed: []member.RemovedHook{conversation.OnMemberLeft(down)}}).Handle(ctx, subOwner, alice.ID); err != nil {
		t.Fatal(err)
	}

	// 群 1 群主自动顺延给 Bob
	gotHandover, err := conversation.NewGetChat(env.DB, env.Files).Handle(ctx, subBob, gHandover.ID)
	if err != nil || gotHandover.OwnerID == nil || *gotHandover.OwnerID != bob.ID {
		t.Fatalf("群主离职后群 1 应自动顺延给 Bob：err=%v dto=%+v", err, gotHandover)
	}
	// 群 2 自动解散
	var soloDisbandedAt *time.Time
	var soloOwnerID *string
	if err := env.DB.NewRaw(`SELECT owner_id, disbanded_at FROM chats WHERE conversation_id = ?`, gSolo.ID).Scan(ctx, &soloOwnerID, &soloDisbandedAt); err != nil {
		t.Fatal(err)
	}
	if soloOwnerID != nil || soloDisbandedAt == nil {
		t.Fatalf("仅剩离职群主的群聊应自动解散：owner=%v disbanded_at=%v", soloOwnerID, soloDisbandedAt)
	}
}
