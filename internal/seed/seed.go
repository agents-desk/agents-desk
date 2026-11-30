// Package seed 写入开发和演示用的账号、工作区、渠道、会话和报表数据，只在开发和演示环境中运行。
package seed

import (
	"context"
	"fmt"
	"io"

	"github.com/cockroachdb/errors"
	"github.com/spf13/cobra"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/authz"
	"github.com/go-tenon/tenon/v2/command"
	"github.com/go-tenon/tenon/v2/crypt"
	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/login"

	"agents-desk/internal/channel"
	"agents-desk/internal/conversation"
	"agents-desk/internal/member"
	"agents-desk/internal/platformadmin"
	"agents-desk/internal/role"
	"agents-desk/internal/team"
	"agents-desk/internal/tenant"
)

// Password 是写入的所有演示账号的统一密码，只用于开发和演示。
const Password = "password"

// Deps 是写入开发和演示数据所需的依赖。
type Deps struct {
	DB           *bun.DB                 // 数据库连接
	Roles        *authz.Store            // 角色与权限存储
	AdminLogins  *login.Realm            // 平台管理员登录域
	MemberLogins *login.Realm            // 工作区成员登录域
	Files        *filesystem.Service     // 文件存储服务
	Crypt        *crypt.Crypt            // 应用密钥
	Addresses    tenant.Addresses        // 工作区地址生成器
	Channels     channel.Registry        // 渠道连接器注册表
	Downstream   conversation.Downstream // 会话下游通知与投递配置
}

// Command 返回 seed 命令：写入开发和演示用的数据，见 Run。
func Command(deps Deps) *cobra.Command {
	return &cobra.Command{
		Use:   "seed",
		Short: "写入开发和演示用的账号和工作区（密码都是 password），只在开发和演示环境中运行",
		Args:  command.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return Run(cmd.Context(), cmd.OutOrStdout(), deps)
		},
	}
}

// Run 通过业务动作写入开发和演示用的数据，已经存在的跳过，可以重复运行：
//   - 平台管理员 admin@example.com；
//   - 示例工作区 demo，主管理员 owner@example.com，以及新建工作区时创建的角色“管理员”“坐席”；
//   - demo 中角色为管理员的 manager@example.com、角色为坐席的 agent@example.com，两人都在线（主管理员是默认的离开）；
//   - demo 中的团队收件箱“一线客服”，轮流分配，成员 manager@、agent@；
//   - demo 中的测试渠道，新会话进入“一线客服”，以及 10 个示例会话，客户用英语、印地语、Hinglish，部分会话 agent@ 已经回复；
//   - demo 中的聊天插件“官网”，新会话进入“一线客服”。
//
// 每一项写入或跳过时向 out 输出一行。
func Run(ctx context.Context, out io.Writer, deps Deps) error {
	db, roles := deps.DB, deps.Roles
	adminLogins, memberLogins := deps.AdminLogins, deps.MemberLogins
	files, keys := deps.Files, deps.Crypt
	addr, channels, down := deps.Addresses, deps.Channels, deps.Downstream

	system := identity.Subject{Type: identity.System, ID: "seed"}

	// 平台管理员
	_, err := platformadmin.NewCreate(db, roles, adminLogins).Handle(ctx, system, "admin", "admin@example.com", Password)
	switch {
	case errors.Is(err, platformadmin.ErrEmailTaken):
		fmt.Fprintln(out, "平台管理员 admin@example.com 已存在，跳过")
	case err != nil:
		return err
	default:
		fmt.Fprintln(out, "已创建平台管理员 admin@example.com，密码", Password)
	}

	// 示例工作区和它的主管理员
	_, err = tenant.NewCreate(db, roles, memberLogins, addr).Handle(ctx, system, tenant.CreateParams{
		Name: "示例工作区", Slug: "demo",
		OwnerEmail: "owner@example.com", OwnerName: "主管理员", OwnerPassword: Password,
	})
	switch {
	case errors.Is(err, tenant.ErrSlugTaken):
		fmt.Fprintln(out, "示例工作区 demo 已存在，跳过")
	case err != nil:
		return err
	default:
		fmt.Fprintln(out, "已创建示例工作区 demo，主管理员 owner@example.com，密码", Password)
	}

	// 示例工作区的其他成员：管理员和坐席，以系统的身份在 demo 中添加，角色是新建工作区时按稳定标识初始化的默认角色
	var demo string
	if err := db.NewRaw("SELECT id FROM tenants WHERE slug = 'demo'").Scan(ctx, &demo); err != nil {
		return errors.Wrap(err, "find demo tenant")
	}
	add := member.NewAdd(db, roles, memberLogins, files)
	inDemo := identity.Subject{Type: identity.System, ID: "seed", Tenant: demo}
	for _, m := range []struct{ email, name, code string }{
		{"manager@example.com", "管理员", role.CodeAdmin},
		{"agent@example.com", "坐席", role.CodeAgent},
	} {
		r, err := roles.RoleByCode(ctx, m.code, demo)
		if err != nil {
			return err
		}
		_, err = add.Handle(ctx, inDemo, member.AddParams{Email: m.email, Name: m.name, Password: Password, RoleID: r.ID})
		switch {
		case errors.Is(err, member.ErrAlreadyMember):
			fmt.Fprintln(out, "成员", m.email, "已在示例工作区中，跳过")
		case err != nil:
			return err
		default:
			fmt.Fprintln(out, "已在示例工作区中添加", m.name, m.email, "，密码", Password)
		}
	}

	// manager@ 和 agent@ 在线，轮流分配时会分给他们；重复运行时保持在线
	for _, email := range []string{"manager@example.com", "agent@example.com"} {
		ref, err := memberLogins.Lookup(ctx, login.Email(email))
		if err != nil {
			return err
		}
		inMember := identity.Subject{Type: member.Type, ID: ref.ID, Tenant: demo}
		if _, err := member.NewSetMyStatus(db).Handle(ctx, inMember, member.StatusSetting{Status: member.Online}); err != nil {
			return err
		}
	}

	// 示例工作区的团队收件箱“一线客服”：轮流分配，成员 manager@、agent@
	t, err := team.NewCreate(db).Handle(ctx, inDemo, team.Changes{Name: "一线客服", Description: "处理客户的第一次咨询", Assignment: team.RoundRobin})
	switch {
	case errors.Is(err, team.ErrNameTaken):
		fmt.Fprintln(out, "团队收件箱 一线客服 已存在，跳过")
	case err != nil:
		return err
	default:
		if err := seedTeamMembers(ctx, out, db, roles, memberLogins, files, inDemo, t.ID); err != nil {
			return err
		}
	}
	if err := seedTagsAndAttributes(ctx, out, db, inDemo); err != nil {
		return err
	}
	if err := seedTicketTypes(ctx, out, db, inDemo); err != nil {
		return err
	}
	if err := seedMacros(ctx, out, db, roles, memberLogins, inDemo); err != nil {
		return err
	}
	if err := seedConversations(ctx, out, db, roles, memberLogins, inDemo, channels, down); err != nil {
		return err
	}
	if err := seedTickets(ctx, out, db, memberLogins, inDemo, down); err != nil {
		return err
	}
	if err := seedInternalChats(ctx, out, db, memberLogins, inDemo, down); err != nil {
		return err
	}
	if err := seedBusinessDemo(ctx, out, db, memberLogins, inDemo, addr, channels, down); err != nil {
		return err
	}
	if err := seedViews(ctx, out, db, memberLogins, inDemo, down); err != nil {
		return err
	}
	if err := seedWidget(ctx, out, db, keys, inDemo); err != nil {
		return err
	}
	if err := seedOmnichannelDemo(ctx, out, db, roles, memberLogins, inDemo, channels, down); err != nil {
		return err
	}
	return seedReportHistory(ctx, out, db, memberLogins, inDemo)
}
