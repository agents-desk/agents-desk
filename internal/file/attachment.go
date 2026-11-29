package file

import (
	"path"
	"slices"
	"strings"

	"github.com/go-tenon/tenon/v2/filesystem"
)

const (
	// MaxAttachmentsHardLimit 是消息接口允许提交的附件数量硬顶，供 OpenAPI schema 与管理后台校验共同遵守。
	MaxAttachmentsHardLimit = 50
	// MaxThumbSize 是视频或文档封面缩略图允许的最大体积。
	MaxThumbSize = 2 * filesystem.MiB
	// MaxImageDimension 是图片附件允许的最大边长（像素），避免异常像素炸弹。
	MaxImageDimension = 10000
	// MaxThumbDimension 是封面缩略图允许的最大边长（像素）。
	MaxThumbDimension = 2048
)

// AttachmentTypes 是会话消息与内部备注允许上传及确认的附件 MIME 白名单（图片排除 SVG、主流音视频及常用文档/压缩包）。
var AttachmentTypes = []string{
	"image/png",
	"image/jpeg",
	"image/webp",
	"image/gif",
	"video/mp4",
	"video/webm",
	"video/quicktime",
	"audio/ogg",
	"audio/mpeg",
	"audio/mp4",
	"audio/webm",
	"audio/wav",
	"audio/aac",
	"audio/flac",
	"audio/amr",
	"application/pdf",
	"application/zip",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	"application/vnd.openxmlformats-officedocument.presentationml.presentation",
	"application/msword",
	"application/vnd.ms-excel",
	"application/vnd.ms-powerpoint",
	"text/plain",
	"text/csv",
	"text/markdown",
	"application/json",
}

// ThumbAccept 是视频或文档封面缩略图允许确认的白名单：仅常见图片格式，限制体积和像素尺寸。
var ThumbAccept = filesystem.Accept{
	Types: []string{
		"image/png",
		"image/jpeg",
		"image/webp",
		"image/gif",
	},
	MaxSize:      MaxThumbSize,
	MaxDimension: MaxThumbDimension,
}

// AttachmentPolicy 是管理后台统一配置的平台附件大小与数量策略。
// 各项体积以 MiB（界面展示为 MB）为单位保存，运行时结合服务器 filesystem.max_upload_size 硬顶折算为字节生效。
// 字段不带 omitempty，以符合 tenon/settings 的零值序列化约定。
type AttachmentPolicy struct {
	MaxAttachments int `json:"max_attachments" minimum:"1" maximum:"50" doc:"单条消息或内部备注最多附带的附件数量"`
	ImageMaxMB     int `json:"image_max_mb" minimum:"1" maximum:"1024" doc:"单张图片附件上限（MB）"`
	AudioMaxMB     int `json:"audio_max_mb" minimum:"1" maximum:"1024" doc:"单个音频或语音附件上限（MB）"`
	FileMaxMB      int `json:"file_max_mb" minimum:"1" maximum:"1024" doc:"单个常用文件附件上限（MB）"`
	VideoMaxMB     int `json:"video_max_mb" minimum:"1" maximum:"1024" doc:"单个视频附件上限（MB）"`
	VisitorMaxMB   int `json:"visitor_max_mb" minimum:"1" maximum:"1024" doc:"网页聊天渠道访客单文件上限（MB）；实际生效取与对应媒体类型上限的较小值"`
}

// DefaultAttachmentPolicy 是平台附件策略的默认值。
var DefaultAttachmentPolicy = AttachmentPolicy{
	MaxAttachments: 10,
	ImageMaxMB:     10,
	AudioMaxMB:     15,
	FileMaxMB:      20,
	VideoMaxMB:     50,
	VisitorMaxMB:   20,
}

// AttachmentLimits 是前端与服务端统一使用的生效附件限制（体积单位均为字节）。
type AttachmentLimits struct {
	MaxAttachments int   `json:"max_attachments" doc:"单条消息或内部备注最多附带的附件数量"`
	MaxImageBytes  int64 `json:"max_image_bytes" doc:"单张图片附件的最大字节数"`
	MaxAudioBytes  int64 `json:"max_audio_bytes" doc:"单个音频或语音附件的最大字节数"`
	MaxFileBytes   int64 `json:"max_file_bytes" doc:"单个常用文件附件的最大字节数"`
	MaxVideoBytes  int64 `json:"max_video_bytes" doc:"单个视频附件的最大字节数"`
}

// ServerMaxUploadMB 将服务器 filesystem.max_upload_size 转换为可用的整数 MiB 上限。
// 未配置（<= 0）时返回 0，小于 1 MiB 时按 1 MiB 下界返回。
func ServerMaxUploadMB(serverMax filesystem.ByteSize) int {
	if serverMax <= 0 {
		return 0
	}
	mb := int(serverMax / filesystem.MiB)
	if mb < 1 {
		return 1
	}
	return mb
}

// MemberLimits 计算工作区成员（坐席回复、内部备注、群聊、工单与外部渠道拉取）当前生效的附件限制。
func (p AttachmentPolicy) MemberLimits(serverMax filesystem.ByteSize) AttachmentLimits {
	limits := AttachmentLimits{
		MaxAttachments: p.MaxAttachments,
		MaxImageBytes:  int64(p.ImageMaxMB) * int64(filesystem.MiB),
		MaxAudioBytes:  int64(p.AudioMaxMB) * int64(filesystem.MiB),
		MaxFileBytes:   int64(p.FileMaxMB) * int64(filesystem.MiB),
		MaxVideoBytes:  int64(p.VideoMaxMB) * int64(filesystem.MiB),
	}
	return limits.Clamp(serverMax)
}

// VisitorLimits 计算网页聊天渠道访客当前生效的附件限制：各项媒体上限额外受 VisitorMaxMB 封顶。
func (p AttachmentPolicy) VisitorLimits(serverMax filesystem.ByteSize) AttachmentLimits {
	limits := p.MemberLimits(serverMax)
	capBytes := int64(p.VisitorMaxMB) * int64(filesystem.MiB)
	if capBytes > 0 {
		limits.MaxImageBytes = min(limits.MaxImageBytes, capBytes)
		limits.MaxAudioBytes = min(limits.MaxAudioBytes, capBytes)
		limits.MaxFileBytes = min(limits.MaxFileBytes, capBytes)
		limits.MaxVideoBytes = min(limits.MaxVideoBytes, capBytes)
	}
	return limits.Clamp(serverMax)
}

// Clamp 将附件限制裁切到安全边界内：数量不超过 MaxAttachmentsHardLimit，各项体积不超过 serverMax（若 > 0）。
func (l AttachmentLimits) Clamp(serverMax filesystem.ByteSize) AttachmentLimits {
	if l.MaxAttachments > MaxAttachmentsHardLimit {
		l.MaxAttachments = MaxAttachmentsHardLimit
	}
	if serverMax > 0 {
		capBytes := int64(serverMax)
		l.MaxImageBytes = min(l.MaxImageBytes, capBytes)
		l.MaxAudioBytes = min(l.MaxAudioBytes, capBytes)
		l.MaxFileBytes = min(l.MaxFileBytes, capBytes)
		l.MaxVideoBytes = min(l.MaxVideoBytes, capBytes)
	}
	return l
}

// MaxUploadBytes 返回当前限制下所有媒体类型中的最大单文件字节数。
func (l AttachmentLimits) MaxUploadBytes() int64 {
	return max(l.MaxImageBytes, l.MaxAudioBytes, l.MaxFileBytes, l.MaxVideoBytes)
}

// MaxBytesForKind 返回指定展示类型（image、video、audio、file）允许的最大文件字节数。
func (l AttachmentLimits) MaxBytesForKind(kind string) int64 {
	switch kind {
	case "image":
		return l.MaxImageBytes
	case "video":
		return l.MaxVideoBytes
	case "audio":
		return l.MaxAudioBytes
	default:
		return l.MaxFileBytes
	}
}

// Accept 返回当前限制对应的文件系统上传/确认白名单。
func (l AttachmentLimits) Accept() filesystem.Accept {
	return filesystem.Accept{
		Types:        slices.Clone(AttachmentTypes),
		MaxSize:      filesystem.ByteSize(l.MaxUploadBytes()),
		MaxDimension: MaxImageDimension,
	}
}

// ClassifyAttachmentKind 根据 MIME 类型和文件名扩展名判断附件展示类型（image、video、audio、file）。
func ClassifyAttachmentKind(filename, contentType string) string {
	ct := strings.ToLower(strings.TrimSpace(contentType))
	if idx := strings.IndexByte(ct, ';'); idx >= 0 {
		ct = strings.TrimSpace(ct[:idx])
	}
	switch {
	case strings.HasPrefix(ct, "image/"):
		return "image"
	case strings.HasPrefix(ct, "video/"):
		return "video"
	case strings.HasPrefix(ct, "audio/"):
		return "audio"
	}
	switch strings.ToLower(path.Ext(strings.TrimSpace(filename))) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif":
		return "image"
	case ".mp4", ".mov", ".webm":
		return "video"
	case ".ogg", ".oga", ".opus", ".mp3", ".m4a", ".wav", ".aac", ".flac", ".amr":
		return "audio"
	default:
		return "file"
	}
}
