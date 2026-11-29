package file

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/filesystem/fileapi"
	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/identity"
)

// AttachmentUploadOptions 配置会话附件上传入口的权限前置检查与动态限额解析函数。
type AttachmentUploadOptions struct {
	Allow         func(context.Context) error
	ResolveLimits func(context.Context) (AttachmentLimits, error)
}

// RegisterAttachmentUpload 在 api 上注册动态限额控制的私盘附件上传路由（POST /files）。
// Huma 请求体上限按 serverMaxUpload 放宽，具体单文件体积按每次请求实时读取的 AttachmentLimits 在落盘前后校验。
func RegisterAttachmentUpload(api *rest.API, protect func(*huma.Operation), files *filesystem.Service, serverMaxUpload filesystem.ByteSize, opts AttachmentUploadOptions) {
	if api == nil || protect == nil {
		panic("file: nil API or protect")
	}
	op := huma.Operation{
		OperationID:   "file-upload",
		Method:        http.MethodPost,
		Path:          "/files",
		Summary:       "上传文件",
		Tags:          []string{"file"},
		DefaultStatus: http.StatusCreated,
		MaxBodyBytes:  int64(serverMaxUpload) + 64<<10,
	}
	protect(&op)
	rest.Register(api, op, func(ctx context.Context, in *fileapi.UploadInput) (*fileapi.Output, error) {
		if opts.Allow != nil {
			if err := opts.Allow(ctx); err != nil {
				return nil, err
			}
		}
		limits := DefaultAttachmentPolicy.MemberLimits(serverMaxUpload)
		if opts.ResolveLimits != nil {
			resolved, err := opts.ResolveLimits(ctx)
			if err != nil {
				return nil, err
			}
			limits = resolved
		}
		owner, _ := identity.FromContext(ctx)
		f := in.RawBody.Data().File

		// 落盘前按客户端已知类型与总上限做快速拒绝，避免明显超限的大文件占用磁盘 I/O。
		if ct := f.ContentType; ct != "" && ct != "application/octet-stream" {
			hintKind := ClassifyAttachmentKind(f.Filename, ct)
			if hintLimit := limits.MaxBytesForKind(hintKind); f.Size > hintLimit {
				slog.WarnContext(ctx, "reject attachment upload exceeding kind limit before write",
					"owner_type", owner.Type, "kind", hintKind, "size", f.Size, "limit", hintLimit)
				return nil, filesystem.ErrNotAccepted.New()
			}
		}

		accept := limits.Accept()
		saved, err := files.Upload(ctx, owner, filesystem.FileInput{
			Disk:         files.PrivateDisk(),
			Filename:     f.Filename,
			ContentType:  f.ContentType,
			Size:         f.Size,
			Accept:       &accept,
			RejectActive: true,
		}, f.File)
		if err != nil {
			return nil, err
		}

		// 按内容嗅探后的真实 MIME 复核对应类型体积上限，防止客户端伪造 Content-Type 绕过分类限额。
		actualKind := ClassifyAttachmentKind(saved.Filename, saved.ContentType)
		if actualLimit := limits.MaxBytesForKind(actualKind); saved.Size > actualLimit {
			slog.WarnContext(ctx, "delete uploaded attachment exceeding detected kind limit",
				"file_id", saved.ID, "owner_type", owner.Type, "kind", actualKind, "size", saved.Size, "limit", actualLimit)
			_ = files.Delete(context.WithoutCancel(ctx), saved.ID)
			return nil, filesystem.ErrNotAccepted.New()
		}

		return &fileapi.Output{Body: saved}, nil
	})
}
