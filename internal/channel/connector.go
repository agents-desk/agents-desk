package channel

import (
	"context"
	"io"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/danielgtaylor/huma/v2"

	"github.com/go-tenon/tenon/v2/contract"
	"github.com/go-tenon/tenon/v2/enum"
	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/filesystem"
)

var (
	// ErrMediaTooLarge 是外部渠道的媒体超出该渠道接口允许下载的大小上限（例如 Telegram Bot API 20 MiB 限制）。
	ErrMediaTooLarge = errorx.Define(errorx.InvalidArgument, "channel.media_too_large")
	// ErrMediaUnavailable 是外部渠道上的媒体已失效、被删除或渠道不支持按需拉取。
	ErrMediaUnavailable = errorx.Define(errorx.NotFound, "channel.media_unavailable")
	// ErrEditExpired 是远端渠道已超过该消息允许编辑的时间窗口。
	ErrEditExpired = errorx.Define(errorx.Conflict, "channel.edit_expired")
	// ErrEditForbidden 是远端渠道拒绝编辑该消息（例如无权限或消息类型不支持编辑）。
	ErrEditForbidden = errorx.Define(errorx.PermissionDenied, "channel.edit_forbidden")
	// ErrDeleteForbidden 是远端渠道拒绝删除该消息（例如在群聊中无管理员删除权限）。
	ErrDeleteForbidden = errorx.Define(errorx.PermissionDenied, "channel.delete_forbidden")
)

// DeleteScope 是删除消息的作用范围。
type DeleteScope string

const (
	DeleteForEveryone DeleteScope = "everyone" // 为会话双方或群内所有人删除
	DeleteForSelf     DeleteScope = "self"     // 仅从本端账号的对话框删除，对方仍可见
)

// DeleteScopes 是全部消息删除作用范围，显示文字来自翻译文件的 channel.delete_scope.<范围>。
var DeleteScopes = enum.New("channel.delete_scope", enum.Item(DeleteForEveryone), enum.Item(DeleteForSelf))

// Schema 让 OpenAPI 中的 DeleteScope 只接受合法的删除作用范围。
func (DeleteScope) Schema(r huma.Registry) *huma.Schema {
	return contract.EnumSchema(r, DeleteScopes)
}

// ExternalRef 描述一条时间线项映射到外部渠道的单条消息身份。
type ExternalRef struct {
	ScopeKey  string // 外部消息 ID 命名空间（例如 Telegram 单聊/普通群为 "account"，超级群/频道为 "channel:<id>"，Bot 渠道为 "<chat_id>"）
	MessageID string // 外部渠道中的消息编号
	Seq       int    // 同一时间线项拆分为多条外部消息时的顺序号，0 为主消息
}

// SendResult 是连接器发出一条消息后的结构化结果。
type SendResult struct {
	ExternalID string        // 主外部消息编号
	Refs       []ExternalRef // 该时间线项对应的全部外部消息引用（含相册多条消息）
	Delivered  bool          // 为 true 表示发出即已送达
}

// EditMessageRequest 是向外部渠道发起原地编辑消息的请求。
type EditMessageRequest struct {
	Channel          *Channel
	ConversationID   string
	ConversationKind string
	Target           DeliveryTarget
	ItemID           string
	Seq              int64
	ScopeKey         string            // 主外部消息的命名空间
	ExternalMsgID    string            // 主外部消息编号（seq=0）
	HasMedia         bool              // 原消息是否附带媒体附件（用于区分正文编辑与媒体说明编辑）
	Text             string            // 新的正文或媒体说明
	Mentions         []ExternalMention // 可选：外部群 @ 提及
}

// DeleteMessagesRequest 是向外部渠道发起单条或批量删除消息的请求。
type DeleteMessagesRequest struct {
	Channel          *Channel
	ConversationID   string
	ConversationKind string
	Target           DeliveryTarget
	ItemIDs          []string
	ScopeKey         string   // 待删外部消息的命名空间
	ExternalMsgIDs   []string // 待删外部消息编号列表
	Scope            DeleteScope
}

// MessageMutator 是支持原地编辑或删除已发出消息的渠道连接器可选接口。
type MessageMutator interface {
	// EditMessage 将外部渠道中的指定消息修改为新正文或媒体说明，返回远端确认的编辑时间。
	EditMessage(ctx context.Context, req EditMessageRequest) (time.Time, error)
	// DeleteMessages 在外部渠道中删除一批指定消息。
	DeleteMessages(ctx context.Context, req DeleteMessagesRequest) error
}

// TransportMode 是渠道连接器的底层接入模式，由各连接器自行封装，核心业务层按 Capabilities 驱动而非按传输模式分支。
type TransportMode string

const (
	TransportWebhook        TransportMode = "webhook"         // 第三方平台经 HTTP Webhook 回调推送（如 Telegram Bot）
	TransportLongConnection TransportMode = "long_connection" // 主程序常驻后台长连接（如企微智能机器人 WS、Telegram 个人号 MTProto）
	TransportRealtimeHub    TransportMode = "realtime_hub"    // 浏览器经应用内实时频道收发（如网页聊天插件、商务沟通链接）
	TransportVirtual        TransportMode = "virtual"         // 进程内虚拟测试渠道
)

// Capabilities 是连接器的能力声明，用于驱动自动化、收件箱回复交互、实时推送和媒体处理。
type Capabilities struct {
	Transport          TransportMode // 底层传输方式
	MessageTypes       []string      // 支持的消息类型，例如 text、image、video、audio、file
	ReadReceipts       bool          // 是否支持报告对方已读回执
	SupportsDirect     bool          // 是否支持 1:1 单聊
	SupportsGroup      bool          // 是否支持群内 @ 机器人或外部群聊
	SupportsMention    bool          // 出站消息是否支持 @ 外部群发言人
	SupportsReplyTo    bool          // 出站消息是否支持引用回复指定消息
	SupportsEdit       bool          // 是否支持原地编辑消息正文或媒体说明
	SupportsDelete     bool          // 是否支持删除已发出消息
	SupportsDeleteMode bool          // 是否区分双向删除（everyone）与仅本端删除（self）
	SupportsRating     bool          // 是否支持会话关闭后向客户展示评价邀请
	SupportsLeadForm   bool          // 是否支持向访客线索展示留资引导
	SupportsStreaming  bool          // 是否支持流式消息更新（企微智能机器人及未来 AI 流式回复）
}

// Attachment 是发到外部渠道的一条消息附带的媒体附件。
type Attachment struct {
	ID          string // 附件 ID
	FileID      string // 主文件 ID
	ThumbFileID string // 封面缩略图文件 ID
	Kind        string // "image"、"video"、"audio" 或 "file"
	Filename    string // 原始文件名
	ContentType string // MIME 类型
	Size        int64  // 文件大小（字节）
	Width       int    // 图片或视频宽度（像素），非图文/视频为 0
	Height      int    // 图片或视频高度（像素），非图文/视频为 0
	DurationMs  int    // 音频或视频时长（毫秒）
	IsVoice     bool   // 是否为语音条消息
	URL         string // 文件的公开地址
	ThumbURL    string // 缩略图或视频封面地址
}

// ExternalMention 描述出站群聊回复中需要 @ 的一位外部发言人。
type ExternalMention struct {
	ExternalUserID string `json:"external_user_id,omitempty" doc:"系统内部 external_users.id（可选）"`
	ExternalID     string `json:"external_id" doc:"第三方平台中的用户编号（如企微 userid、Telegram user_id）"`
	Name           string `json:"name" doc:"发言人显示名称"`
}

// DeliveryTargetKind 是出站投递目标的种类。
type DeliveryTargetKind string

const (
	TargetContact DeliveryTargetKind = "contact" // 1:1 单聊联系人
	TargetGroup   DeliveryTargetKind = "group"   // 外部群（群内 @ 机器人或商务外部群）
)

// DeliveryTarget 描述出站消息的投递目标与平台地址。
type DeliveryTarget struct {
	Kind            DeliveryTargetKind // contact 或 group
	ContactID       string             // TargetContact 时为联系人 ID
	ExternalGroupID string             // TargetGroup 时为外部群 ID（服务型外部群非空）
	ExternalTo      string             // 对方或群在渠道中的外部地址（如 userid、chat_id、peer key）
}

// Outgoing 是要发到外部渠道的一条消息。
type Outgoing struct {
	Channel           *Channel
	ConversationID    string            // 消息所在的会话
	ConversationKind  string            // 会话的种类（service、ticket 或 chat）；实时频道用它决定推送事件的类型
	ItemID            string            // 时间线中这条消息的 ID，连接器可以用它去重
	Seq               int64             // 这条消息在时间线中的序号
	Target            DeliveryTarget    // 结构化投递目标（单聊或外部群）
	ContactID         string            // 冗余兼容：Target.ContactID
	ExternalTo        string            // 冗余兼容：Target.ExternalTo
	ReplyToExternalID string            // 可选：需要引用回复的外部消息编号
	Mentions          []ExternalMention // 可选：群聊回复时要 @ 的外部发言人列表
	ReplyContext      map[string]any    // 可选：来自入站消息的短期协议回复上下文（如企微 req_id、钉钉 sessionWebhook）
	Text              string            // 发给对方的文字
	Attachments       []Attachment      // 附带的媒体附件
}

// FetchedMedia 是连接器按外部引用流式拉取到的媒体正文与提示信息。调用方负责关闭 Body。
type FetchedMedia struct {
	Body        io.ReadCloser // 媒体正文流
	Filename    string        // 渠道推断的文件名（可为空）
	ContentType string        // 渠道声明的 MIME 类型（可为空）
	Size        int64         // 已知字节数；未知时为 -1（filesystem.UnknownSize）
}

// MediaFetcher 是支持按外部引用异步或按需拉取媒体流的渠道连接器可选接口。
type MediaFetcher interface {
	FetchMedia(ctx context.Context, ch *Channel, ref string, maxBytes int64) (*FetchedMedia, error)
}

// MediaIngestOptions 是连接器将远端媒体直接摄取为正式文件时的校验与进度参数。
type MediaIngestOptions struct {
	Filename    string              // 外部元数据文件名提示
	ContentType string              // 外部元数据 MIME 提示
	Accept      filesystem.Accept   // 内容类型、尺寸与体积白名单
	MaxBytes    int64               // 该媒体类型允许的最大字节数
	OnProgress  func(written int64) // 可选：流式拉取与写入期间的累计字节进度回调
}

// MediaIngestor 是支持将远端媒体直接流式摄取为 ready 文件的连接器可选接口。
// 多实例长连接渠道（如 Telegram 个人号）由持有连接的实例直接完成下载与 Ingest，避免跨实例经 S3 二次中转。
type MediaIngestor interface {
	IngestMedia(ctx context.Context, ch *Channel, ref string, opts MediaIngestOptions) (filesystem.File, error)
}

// Connector 是一种渠道的连接器：把时间线中的消息发到外部渠道。收到的消息和回执由连接器调用会话的业务动作写入。
// 写入收到的消息时，外部消息编号必须在渠道内全局唯一（通常要拼上会话标识），会话按它去重，见 conversation.ReceiveParams。
type Connector interface {
	// Capabilities 返回连接器的能力声明。
	Capabilities() Capabilities
	// Send 把消息 m 发到外部渠道，返回外部编号、全部外部消息引用和送达状态。
	// 同一条消息可能被调用多次，连接器按 m.ItemID 去重。
	Send(ctx context.Context, m Outgoing) (SendResult, error)
}

// Runner 是需要后台常驻连接（如企微智能机器人 WebSocket、Telegram 个人号 MTProto）的渠道管理器统一生命周期接口。
// 入口在 worker 中统一拉起所有 Runner 并在停止时平滑退出，无需为每种长连接协议单独硬编码启动逻辑。
type Runner interface {
	// Name 返回管理器名称，用于日志与排障识别。
	Name() string
	// Run 阻塞运行直到 ctx 取消或遇到不可恢复的系统错误。
	Run(ctx context.Context) error
	// Wake 通知管理器立即重新对齐数据库中的已启用渠道配置。
	Wake()
}

// Registry 按渠道的种类找到连接器，在入口中装配。
type Registry map[Kind]Connector

// Connector 返回种类 kind 的连接器；没有登记时返回错误。
func (r Registry) Connector(kind Kind) (Connector, error) {
	c, ok := r[kind]
	if !ok {
		return nil, errors.Newf("channel: no connector for kind %q", kind)
	}
	return c, nil
}

// KindsWithTransport 返回已登记的连接器中使用指定传输模式的渠道种类列表。
func (r Registry) KindsWithTransport(mode TransportMode) []Kind {
	var out []Kind
	for kind, conn := range r {
		if conn != nil && conn.Capabilities().Transport == mode {
			out = append(out, kind)
		}
	}
	return out
}

// TestConnector 是测试渠道的连接器：消息不发往任何地方，直接记为已送达。开发、演示和测试用。
type TestConnector struct{}

var _ MessageMutator = TestConnector{}

// Capabilities 返回测试渠道的能力：支持单聊、群内 @、引用与提及、编辑与删除、评价与留资，没有已读回执。
func (TestConnector) Capabilities() Capabilities {
	return Capabilities{
		Transport:          TransportVirtual,
		MessageTypes:       []string{"text", "image", "video", "audio", "file"},
		SupportsDirect:     true,
		SupportsGroup:      true,
		SupportsMention:    true,
		SupportsReplyTo:    true,
		SupportsEdit:       true,
		SupportsDelete:     true,
		SupportsDeleteMode: true,
		SupportsRating:     true,
		SupportsLeadForm:   true,
	}
}

// Send 不发送，用时间线中的消息 ID 作为外部编号，并报告已送达。
func (TestConnector) Send(_ context.Context, m Outgoing) (SendResult, error) {
	id := "test-" + m.ItemID
	return SendResult{
		ExternalID: id,
		Refs:       []ExternalRef{{ScopeKey: "test", MessageID: id, Seq: 0}},
		Delivered:  true,
	}, nil
}

// EditMessage 直接确认测试渠道中的消息编辑。
func (TestConnector) EditMessage(_ context.Context, _ EditMessageRequest) (time.Time, error) {
	return time.Now().UTC(), nil
}

// DeleteMessages 直接确认测试渠道中的消息删除。
func (TestConnector) DeleteMessages(_ context.Context, _ DeleteMessagesRequest) error {
	return nil
}

// DefaultRegistry 返回不依赖其他资源的内置连接器：测试渠道。需要资源的连接器（网页聊天插件、Telegram、企微等）由入口加入。
func DefaultRegistry() Registry { return Registry{Test: TestConnector{}} }
