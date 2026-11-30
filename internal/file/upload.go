package file

import (
	"context"

	"github.com/danielgtaylor/huma/v2"

	"github.com/go-tenon/tenon/v2/filesystem"
	"github.com/go-tenon/tenon/v2/filesystem/fileapi"
	"github.com/go-tenon/tenon/v2/httpx/rest"
)

// AttachmentUploadOptions 配置会话附件上传入口的权限前置检查、活跃文件策略与动态限额解析函数。
type AttachmentUploadOptions struct {
	Allow         func(context.Context) error
	AllowActive   bool // 为 true 时允许上传 HTML、SVG、XML、JavaScript 等文件（下载层仍强制附件与沙箱隔离）
	ResolveLimits func(context.Context) (AttachmentLimits, error)
}

// RegisterAttachmentUpload 在 api 上注册动态限额控制的会话附件上传路由组（含 S3 直传、分片上传与本地磁盘回退）。
func RegisterAttachmentUpload(api *rest.API, protect func(*huma.Operation), files *filesystem.Service, serverMaxUpload filesystem.ByteSize, opts AttachmentUploadOptions) {
	if api == nil || protect == nil {
		panic("file: nil API or protect")
	}
	resolve := func(ctx context.Context) (AttachmentLimits, error) {
		if opts.ResolveLimits != nil {
			return opts.ResolveLimits(ctx)
		}
		return DefaultAttachmentPolicy.MemberLimits(serverMaxUpload), nil
	}
	fileapi.Register(api, protect, files, serverMaxUpload, fileapi.UploadOptions{
		Allow:       opts.Allow,
		AllowActive: opts.AllowActive,
		ResolveAccept: func(ctx context.Context) (*filesystem.Accept, error) {
			limits, err := resolve(ctx)
			if err != nil {
				return nil, err
			}
			accept := limits.Accept()
			return &accept, nil
		},
		Validate: func(ctx context.Context, filename, contentType string, size int64) error {
			limits, err := resolve(ctx)
			if err != nil {
				return err
			}
			kind := ClassifyAttachmentKind(filename, contentType)
			if limit := limits.MaxBytesForKind(kind); size > limit {
				return filesystem.ErrNotAccepted.New()
			}
			return nil
		},
	})
}
