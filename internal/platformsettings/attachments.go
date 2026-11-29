package platformsettings

import (
	"context"
	"log/slog"

	"github.com/uptrace/bun"

	"github.com/go-tenon/tenon/v2/activity"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/settings"

	"agents-desk/internal/file"
)

// ErrExceedsServerLimit 表示配置的附件体积上限超过了服务器配置文件中的 filesystem.max_upload_size 硬顶。
var ErrExceedsServerLimit = errorx.Define(errorx.InvalidArgument, "platform_settings.exceeds_server_limit")

// NewAttachmentsGroup 返回平台附件策略设置的存储组。
func NewAttachmentsGroup(db bun.IDB) *settings.Group[file.AttachmentPolicy] {
	return settings.New(db, "platform.attachments", file.DefaultAttachmentPolicy)
}

// AttachmentsSettingsDTO 是管理员读取附件策略设置的响应：包含当前配置项与服务器硬顶上限（MB）。
type AttachmentsSettingsDTO struct {
	file.AttachmentPolicy
	ServerMaxUploadMB int `json:"server_max_upload_mb" doc:"服务器配置的单文件上传硬顶（MB），各项体积上限均不得超过此值"`
}

// AttachmentsSettingsOutput 是 GET / PUT /settings/attachments 的响应体。
type AttachmentsSettingsOutput struct {
	Body AttachmentsSettingsDTO
}

// AttachmentsSettingsInput 是 PUT /settings/attachments 的请求体。
type AttachmentsSettingsInput struct {
	Body file.AttachmentPolicy
}

// GetAttachments 读取平台附件策略设置与服务器硬顶上限。
type GetAttachments struct {
	group           *settings.Group[file.AttachmentPolicy]
	serverMaxUpload filesystem.ByteSize
}

// NewGetAttachments 返回读取平台附件策略设置的动作。
func NewGetAttachments(group *settings.Group[file.AttachmentPolicy], serverMaxUpload filesystem.ByteSize) *GetAttachments {
	return &GetAttachments{group: group, serverMaxUpload: serverMaxUpload}
}

// Handle 读取当前生效的平台附件策略设置与服务器硬顶（MB）。
func (a *GetAttachments) Handle(ctx context.Context) (AttachmentsSettingsDTO, error) {
	v, err := a.group.Get(ctx)
	if err != nil {
		return AttachmentsSettingsDTO{}, err
	}
	return AttachmentsSettingsDTO{
		AttachmentPolicy:  v,
		ServerMaxUploadMB: file.ServerMaxUploadMB(a.serverMaxUpload),
	}, nil
}

// HTTP 处理 GET /settings/attachments。
func (a *GetAttachments) HTTP(ctx context.Context, _ *struct{}) (*AttachmentsSettingsOutput, error) {
	dto, err := a.Handle(ctx)
	if err != nil {
		return nil, err
	}
	return &AttachmentsSettingsOutput{Body: dto}, nil
}

// SaveAttachments 校验并保存平台附件策略设置。
type SaveAttachments struct {
	db              *bun.DB
	group           *settings.Group[file.AttachmentPolicy]
	serverMaxUpload filesystem.ByteSize
}

// NewSaveAttachments 返回保存平台附件策略设置的动作。
func NewSaveAttachments(db *bun.DB, group *settings.Group[file.AttachmentPolicy], serverMaxUpload filesystem.ByteSize) *SaveAttachments {
	return &SaveAttachments{db: db, group: group, serverMaxUpload: serverMaxUpload}
}

// Handle 校验附件策略不超过服务器硬顶并写入数据库，有变更时在同事务记录操作日志。
func (a *SaveAttachments) Handle(ctx context.Context, subject identity.Subject, next file.AttachmentPolicy) (AttachmentsSettingsDTO, error) {
	serverMaxMB := file.ServerMaxUploadMB(a.serverMaxUpload)
	if a.serverMaxUpload > 0 {
		checks := []struct {
			field string
			value int
		}{
			{"image_max_mb", next.ImageMaxMB},
			{"audio_max_mb", next.AudioMaxMB},
			{"file_max_mb", next.FileMaxMB},
			{"video_max_mb", next.VideoMaxMB},
			{"visitor_max_mb", next.VisitorMaxMB},
		}
		for _, c := range checks {
			if int64(c.value)*int64(filesystem.MiB) > int64(a.serverMaxUpload) {
				return AttachmentsSettingsDTO{}, ErrExceedsServerLimit.New(
					errorx.Field(c.field),
					errorx.Public("max_mb", serverMaxMB),
				)
			}
		}
	}

	var changed []string
	err := database.RunInTx(ctx, a.db, nil, func(ctx context.Context, tx database.Tx) error {
		err := a.group.WithDB(tx).Update(ctx, func(cur *file.AttachmentPolicy) error {
			changed = a.group.Diff(*cur, next)
			*cur = next
			return nil
		})
		if err != nil || len(changed) == 0 {
			return err
		}
		return activity.Record(ctx, tx, subject, activity.Activity{
			Event: "platform_settings.attachments_updated", TargetType: "settings", TargetID: "attachments",
			Properties: map[string]any{"changed": changed},
		})
	})
	if err != nil {
		return AttachmentsSettingsDTO{}, err
	}
	if len(changed) > 0 {
		slog.InfoContext(ctx, "platform attachment policy updated", "admin_id", subject.ID, "changed", changed)
	}
	return AttachmentsSettingsDTO{
		AttachmentPolicy:  next,
		ServerMaxUploadMB: serverMaxMB,
	}, nil
}

// HTTP 处理 PUT /settings/attachments。
func (a *SaveAttachments) HTTP(ctx context.Context, in *AttachmentsSettingsInput) (*AttachmentsSettingsOutput, error) {
	sub, _ := identity.FromContext(ctx)
	saved, err := a.Handle(ctx, sub, in.Body)
	if err != nil {
		return nil, err
	}
	return &AttachmentsSettingsOutput{Body: saved}, nil
}
