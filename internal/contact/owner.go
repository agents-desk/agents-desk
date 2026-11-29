package contact

import (
	"context"
	"database/sql"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/activity"
	"github.com/go-tenon/tenon/v2/authz"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/identity"

	"agents-desk/internal/member"
)

// OwnerSource 是联系人归属关系的建立来源。
type OwnerSource string

const (
	OwnerSourceChannel  OwnerSource = "channel"  // 个人商务渠道自动建联
	OwnerSourceManual   OwnerSource = "manual"   // 成员或管理员手动设置
	OwnerSourceHandover OwnerSource = "handover" // 成员离职或转岗工作交接
)

// 归属成员筛选的语义保留值，供列表、保存视图与导出共用。
const (
	OwnerFilterMe         = "me"         // 归属于当前登录成员
	OwnerFilterUnassigned = "unassigned" // 尚未分配任何归属成员
)

// ErrInvalidOwner 是指定的归属成员不存在、已停用或不属于当前工作区。
var ErrInvalidOwner = errorx.Define(errorx.InvalidArgument, "contact.invalid_owner")

// Owner 是联系人与工作区成员之间的显式归属关系，每个联系人最多一位主负责人（IsPrimary = true）。
type Owner struct {
	bun.BaseModel `bun:"table:contact_owners"`

	TenantID  string      `bun:"tenant_id,notnull"`
	ContactID string      `bun:"contact_id,pk"`
	MemberID  string      `bun:"member_id,pk"`
	IsPrimary bool        `bun:"is_primary,notnull"`
	Source    OwnerSource `bun:"source,notnull"`
	CreatedAt time.Time   `bun:"created_at,notnull"`
}

// OwnerSummary 是接口中联系人归属成员的概要信息，主负责人排在首位。
type OwnerSummary struct {
	ID        string `json:"id" doc:"归属成员 ID"`
	Name      string `json:"name" doc:"归属成员姓名"`
	Title     string `json:"title,omitempty" doc:"归属成员职位"`
	IsPrimary bool   `json:"is_primary" doc:"是否为主负责人"`
}

// ensureChannelOwner 在事务 tx 中为新建渠道身份的联系人 contactID 建立来自个人商务渠道的归属关系；
// 若该联系人尚无主负责人，自动将 memberID 设为主负责人。
func ensureChannelOwner(ctx context.Context, tx bun.IDB, tenantID, contactID, memberID string, at time.Time) error {
	if tenantID == "" || contactID == "" || memberID == "" {
		return nil
	}
	if _, err := tx.NewRaw(
		`INSERT INTO contact_owners (tenant_id, contact_id, member_id, is_primary, source, created_at)
		 VALUES (?, ?, ?, false, ?, ?)
		 ON CONFLICT (contact_id, member_id) DO NOTHING`,
		tenantID, contactID, memberID, string(OwnerSourceChannel), at,
	).Exec(ctx); err != nil {
		return errors.Wrap(err, "insert channel contact owner")
	}
	if _, err := tx.NewRaw(
		`UPDATE contact_owners
		 SET is_primary = true
		 WHERE tenant_id = ? AND contact_id = ? AND member_id = ?
		   AND NOT EXISTS (
		     SELECT 1 FROM contact_owners WHERE contact_id = ? AND is_primary = true
		   )`,
		tenantID, contactID, memberID, contactID,
	).Exec(ctx); err != nil {
		return errors.Wrap(err, "promote initial contact primary owner")
	}
	return nil
}

// mergeOwners 在合并事务内将 sourceID 的归属关系并入 targetID：
// 目标保留原有主负责人；若目标无主负责人则优先继承来源的主负责人（或最早归属成员）。
func mergeOwners(ctx context.Context, tx bun.IDB, tenantID, targetID, sourceID string) error {
	var sourcePrimary string
	err := tx.NewSelect().Table("contact_owners").Column("member_id").
		Where("tenant_id = ? AND contact_id = ? AND is_primary = true", tenantID, sourceID).
		Scan(ctx, &sourcePrimary)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return errors.Wrap(err, "load source primary contact owner")
	}

	if _, err := tx.NewRaw(
		`INSERT INTO contact_owners (tenant_id, contact_id, member_id, is_primary, source, created_at)
		 SELECT tenant_id, ?, member_id, false, source, created_at
		 FROM contact_owners
		 WHERE tenant_id = ? AND contact_id = ?
		 ON CONFLICT (contact_id, member_id) DO NOTHING`,
		targetID, tenantID, sourceID,
	).Exec(ctx); err != nil {
		return errors.Wrap(err, "merge contact owners")
	}
	if _, err := tx.NewRaw(
		`DELETE FROM contact_owners WHERE tenant_id = ? AND contact_id = ?`,
		tenantID, sourceID,
	).Exec(ctx); err != nil {
		return errors.Wrap(err, "delete source contact owners")
	}

	hasPrimary, err := tx.NewSelect().Table("contact_owners").
		Where("tenant_id = ? AND contact_id = ? AND is_primary = true", tenantID, targetID).
		Exists(ctx)
	if err != nil {
		return errors.Wrap(err, "check target primary contact owner")
	}
	if hasPrimary {
		return nil
	}
	if sourcePrimary != "" {
		if _, err := tx.NewRaw(
			`UPDATE contact_owners SET is_primary = true
			 WHERE tenant_id = ? AND contact_id = ? AND member_id = ?`,
			tenantID, targetID, sourcePrimary,
		).Exec(ctx); err != nil {
			return errors.Wrap(err, "inherit source primary contact owner")
		}
		return nil
	}
	return promoteOldestOwner(ctx, tx, tenantID, targetID)
}

// HandoverOwners 在成员工作交接事务中把 fromMemberID 在工作区 tenantID 名下的联系人归属原子转移给 toMemberID。
// 返回转移的联系人数量；若原成员为主负责人，接收成员在转移后成为该联系人的主负责人（目标尚无主负责人时）。
func HandoverOwners(ctx context.Context, tx bun.IDB, tenantID, fromMemberID, toMemberID string, at time.Time) (int, error) {
	if tenantID == "" || fromMemberID == "" || toMemberID == "" || fromMemberID == toMemberID {
		return 0, nil
	}
	var rows []Owner
	if err := tx.NewSelect().Model(&rows).
		Where("tenant_id = ? AND member_id = ?", tenantID, fromMemberID).
		OrderExpr("contact_id ASC").For("UPDATE").Scan(ctx); err != nil {
		return 0, errors.Wrap(err, "load contact owners for handover")
	}
	if len(rows) == 0 {
		return 0, nil
	}
	for _, r := range rows {
		if _, err := tx.NewRaw(
			`INSERT INTO contact_owners (tenant_id, contact_id, member_id, is_primary, source, created_at)
			 VALUES (?, ?, ?, false, ?, ?)
			 ON CONFLICT (contact_id, member_id) DO NOTHING`,
			tenantID, r.ContactID, toMemberID, string(OwnerSourceHandover), at,
		).Exec(ctx); err != nil {
			return 0, errors.Wrap(err, "insert handover contact owner")
		}
		if _, err := tx.NewRaw(
			`DELETE FROM contact_owners WHERE tenant_id = ? AND contact_id = ? AND member_id = ?`,
			tenantID, r.ContactID, fromMemberID,
		).Exec(ctx); err != nil {
			return 0, errors.Wrap(err, "delete handed-over contact owner")
		}
		if r.IsPrimary {
			if _, err := tx.NewRaw(
				`UPDATE contact_owners SET is_primary = true
				 WHERE tenant_id = ? AND contact_id = ? AND member_id = ?
				   AND NOT EXISTS (
				     SELECT 1 FROM contact_owners WHERE contact_id = ? AND is_primary = true
				   )`,
				tenantID, r.ContactID, toMemberID, r.ContactID,
			).Exec(ctx); err != nil {
				return 0, errors.Wrap(err, "promote handover primary contact owner")
			}
		}
	}
	return len(rows), nil
}

// OnMemberRemoved 在成员离开工作区时清理其在该工作区中的联系人归属，
// 并对失去主负责人但仍有其他归属成员的联系人自动晋升最早的剩余归属成员为主负责人。
func OnMemberRemoved(ctx context.Context, tx database.Tx, tenantID, memberID string) error {
	var affected []string
	if err := tx.NewSelect().Table("contact_owners").Column("contact_id").
		Where("tenant_id = ? AND member_id = ? AND is_primary = true", tenantID, memberID).
		Scan(ctx, &affected); err != nil {
		return errors.Wrap(err, "load primary contacts of removed member")
	}
	if _, err := tx.NewRaw(
		`DELETE FROM contact_owners WHERE tenant_id = ? AND member_id = ?`,
		tenantID, memberID,
	).Exec(ctx); err != nil {
		return errors.Wrap(err, "delete contact owners of removed member")
	}
	for _, cid := range affected {
		if err := promoteOldestOwner(ctx, tx, tenantID, cid); err != nil {
			return err
		}
	}
	return nil
}

// promoteOldestOwner 在联系人 contactID 尚无主负责人时，将最早建立归属的成员晋升为主负责人。
func promoteOldestOwner(ctx context.Context, tx bun.IDB, tenantID, contactID string) error {
	var nextMember string
	err := tx.NewSelect().Table("contact_owners").Column("member_id").
		Where("tenant_id = ? AND contact_id = ?", tenantID, contactID).
		OrderExpr("created_at ASC, member_id ASC").Limit(1).Scan(ctx, &nextMember)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return errors.Wrap(err, "find fallback primary contact owner")
	}
	_, err = tx.NewRaw(
		`UPDATE contact_owners SET is_primary = true
		 WHERE tenant_id = ? AND contact_id = ? AND member_id = ?
		   AND NOT EXISTS (
		     SELECT 1 FROM contact_owners WHERE contact_id = ? AND is_primary = true
		   )`,
		tenantID, contactID, nextMember, contactID,
	).Exec(ctx)
	return errors.Wrap(err, "promote fallback primary contact owner")
}

// loadOwnersByContact 批量查询一批联系人在工作区 tenantID 中的归属成员列表（主负责人排首位，其余按建立时间升序）。
func loadOwnersByContact(ctx context.Context, db bun.IDB, tenantID string, contactIDs []string) (map[string][]OwnerSummary, error) {
	out := make(map[string][]OwnerSummary, len(contactIDs))
	if len(contactIDs) == 0 {
		return out, nil
	}
	var rows []struct {
		ContactID string `bun:"contact_id"`
		MemberID  string `bun:"member_id"`
		Name      string `bun:"name"`
		Title     string `bun:"title"`
		IsPrimary bool   `bun:"is_primary"`
	}
	err := db.NewSelect().
		TableExpr("contact_owners AS co").
		Join("JOIN members AS m ON m.id = co.member_id").
		Column("co.contact_id", "co.member_id", "co.is_primary").
		ColumnExpr("m.name AS name").
		ColumnExpr("m.title AS title").
		Where("co.tenant_id = ? AND co.contact_id IN (?)", tenantID, bun.In(contactIDs)).
		OrderExpr("co.contact_id ASC, co.is_primary DESC, co.created_at ASC, co.member_id ASC").
		Scan(ctx, &rows)
	if err != nil {
		return nil, errors.Wrap(err, "load contact owners")
	}
	for _, r := range rows {
		out[r.ContactID] = append(out[r.ContactID], OwnerSummary{
			ID:        r.MemberID,
			Name:      r.Name,
			Title:     r.Title,
			IsPrimary: r.IsPrimary,
		})
	}
	return out, nil
}

// SetOwnersBody 是整体设置联系人归属成员与主负责人的请求体。
type SetOwnersBody struct {
	MemberIDs       []string `json:"member_ids" maxItems:"20" doc:"归属成员 ID 列表，传空数组清空全部归属"`
	PrimaryMemberID string   `json:"primary_member_id,omitempty" doc:"主负责人成员 ID；留空时默认取 member_ids 第一项"`
}

// SetOwnersInput 是设置联系人归属成员的 HTTP 请求。
type SetOwnersInput struct {
	ID   string `path:"id" format:"uuid"`
	Body SetOwnersBody
}

// SetOwners 更新工作区中联系人的归属成员与主负责人。
type SetOwners struct {
	db    *bun.DB
	roles *authz.Store
}

// NewSetOwners 返回设置联系人归属成员的动作；roles 用于校验归属成员属于当前工作区。
func NewSetOwners(db *bun.DB, roles *authz.Store) *SetOwners {
	return &SetOwners{db: db, roles: roles}
}

// Handle 校验权限与成员归属后原子替换联系人的归属成员与主负责人，写入审计日志并返回最新完整资料。
func (a *SetOwners) Handle(ctx context.Context, sub identity.Subject, id string, b SetOwnersBody) (*ContactDetailDTO, error) {
	seen := make(map[string]bool, len(b.MemberIDs)+1)
	memberIDs := make([]string, 0, len(b.MemberIDs)+1)
	for _, raw := range b.MemberIDs {
		mid := strings.TrimSpace(raw)
		if mid == "" || seen[mid] {
			continue
		}
		if _, err := uuid.Parse(mid); err != nil {
			return nil, ErrInvalidOwner.New(errorx.Field("member_ids"))
		}
		seen[mid] = true
		memberIDs = append(memberIDs, mid)
	}
	primaryID := strings.TrimSpace(b.PrimaryMemberID)
	if primaryID != "" {
		if _, err := uuid.Parse(primaryID); err != nil {
			return nil, ErrInvalidOwner.New(errorx.Field("primary_member_id"))
		}
		if !seen[primaryID] {
			seen[primaryID] = true
			memberIDs = append([]string{primaryID}, memberIDs...)
		}
	} else if len(memberIDs) > 0 {
		primaryID = memberIDs[0]
	}

	var updated *Contact
	err := database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		c, err := findVisible(ctx, tx, sub, id, true)
		if err != nil {
			return err
		}
		// 校验每个指定成员均属于当前工作区且未停用
		for _, mid := range memberIDs {
			m, err := member.Find(ctx, tx, mid)
			if err != nil {
				if errors.Is(err, member.ErrNotFound) {
					return ErrInvalidOwner.New(errorx.Field("member_ids"))
				}
				return err
			}
			if m.DisabledAt != nil {
				return ErrInvalidOwner.New(errorx.Field("member_ids"))
			}
			if a.roles != nil {
				rs, err := a.roles.WithDB(tx).RolesOf(ctx, m.Ref(), sub.Tenant)
				if err != nil {
					return errors.Wrap(err, "check contact owner tenant roles")
				}
				if len(rs) == 0 {
					return ErrInvalidOwner.New(errorx.Field("member_ids"))
				}
			}
		}

		var existing []Owner
		if err := tx.NewSelect().Model(&existing).
			Where("tenant_id = ? AND contact_id = ?", sub.Tenant, c.ID).
			For("UPDATE").Scan(ctx); err != nil {
			return errors.Wrap(err, "load existing contact owners")
		}
		existingByMember := make(map[string]Owner, len(existing))
		for _, o := range existing {
			existingByMember[o.MemberID] = o
		}

		// 删除不再属于归属列表的成员
		for mid := range existingByMember {
			if !slices.Contains(memberIDs, mid) {
				if _, err := tx.NewRaw(
					`DELETE FROM contact_owners WHERE tenant_id = ? AND contact_id = ? AND member_id = ?`,
					sub.Tenant, c.ID, mid,
				).Exec(ctx); err != nil {
					return errors.Wrap(err, "delete removed contact owner")
				}
			}
		}
		// 先重置当前主负责人标记，避开部分唯一索引冲突
		if _, err := tx.NewRaw(
			`UPDATE contact_owners SET is_primary = false WHERE tenant_id = ? AND contact_id = ? AND is_primary = true`,
			sub.Tenant, c.ID,
		).Exec(ctx); err != nil {
			return errors.Wrap(err, "clear contact primary owner")
		}

		at := database.Now()
		for _, mid := range memberIDs {
			if _, ok := existingByMember[mid]; !ok {
				if _, err := tx.NewRaw(
					`INSERT INTO contact_owners (tenant_id, contact_id, member_id, is_primary, source, created_at)
					 VALUES (?, ?, ?, false, ?, ?)`,
					sub.Tenant, c.ID, mid, string(OwnerSourceManual), at,
				).Exec(ctx); err != nil {
					return errors.Wrap(err, "insert manual contact owner")
				}
			}
		}
		if primaryID != "" {
			if _, err := tx.NewRaw(
				`UPDATE contact_owners SET is_primary = true WHERE tenant_id = ? AND contact_id = ? AND member_id = ?`,
				sub.Tenant, c.ID, primaryID,
			).Exec(ctx); err != nil {
				return errors.Wrap(err, "set contact primary owner")
			}
		}

		if err := activity.Record(ctx, tx, sub, activity.Activity{
			Event: "contact.owners_updated", TargetType: string(Type), TargetID: c.ID,
			Properties: map[string]any{
				"name":              c.Name,
				"member_ids":        memberIDs,
				"primary_member_id": primaryID,
			},
		}); err != nil {
			return err
		}
		slog.InfoContext(ctx, "updated contact owners",
			"tenant_id", sub.Tenant, "contact_id", c.ID, "owners", len(memberIDs), "primary_member_id", primaryID)
		updated = c
		return nil
	})
	if err != nil {
		return nil, err
	}
	return loadDetail(ctx, a.db, sub, updated)
}

// HTTP 处理 PUT /t/{slug}/api/contacts/{id}/owners。
func (a *SetOwners) HTTP(ctx context.Context, in *SetOwnersInput) (*ContactDetailOutput, error) {
	sub, _ := identity.FromContext(ctx)
	d, err := a.Handle(ctx, sub, in.ID, in.Body)
	if err != nil {
		return nil, err
	}
	return &ContactDetailOutput{Body: *d}, nil
}
