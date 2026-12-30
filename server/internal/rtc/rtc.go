// Package rtc 定义实时音视频内核的中性抽象：房间内核（Provider）与推流入口（IngestProvider）。
// 设计目标：
//   - api 层只依赖本包接口，不出现任何具体内核（LiveKit / SRS / 自研 P2P …）的类型与术语；
//   - 每个实现自带配置键（命名空间隔离），换实现时旧配置原样保留，新实现读自己的键，
//     不需要迁移或改造既有配置；
//   - 浏览器可见地址与同源代理上游都由实现声明，接入层只负责挂路由与兜底推导。
package rtc

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ErrNoParticipant 目标用户在指定房间内没有参与者（服务端静音等操作的前置条件不满足）。
var ErrNoParticipant = errors.New("目标用户不在房间")

// DefaultClientSTUN 面向浏览器的默认 STUN 列表（client_stun_servers 配置键的 Default）。
// 全局策略，不属于任一内核实现；并列两个地域，浏览器并行探测。
const DefaultClientSTUN = "stun.miwifi.com:3478,stun.l.google.com:19302"

// Identity 组装内核参与者 identity：`u{user_id}` 或 `u{user_id}-{设备标签}`。
// 主体用 user_id 而非用户名是硬约束：用户名可改、改后旧名即释放、且字符集含 `-`，
// 拿它做判定键会在改名后让归属错位，也会让互为前缀的两个用户名彼此误伤
//（禁言一个掐掉另一个的推流）。用户名只经参与者元数据（Meta）下发，纯展示。
func Identity(userID int64, tag string) string {
	s := "u" + strconv.FormatInt(userID, 10)
	if tag == "" {
		return s
	}
	return s + "-" + tag
}

// MatchesUser identity 是否归属该用户（identity 约定见 Identity）。
// kick/禁言等按用户扫参与者的实现统一用它，避免各处手写主体解析漂移。
func MatchesUser(identity string, userID int64) bool {
	subject, _, _ := strings.Cut(identity, "-")
	return subject == "u"+strconv.FormatInt(userID, 10)
}

// Meta 参与者元数据，由 hearth 组好、内核原样透传给观众端。
// 身份判定一律走 identity 里的 user_id，本结构只承载展示信息与设备类别——
// 前端据此显示名字、聚合设备、识别推流设备，不再解析 identity。
type Meta struct {
	UID      int64  `json:"uid"`
	Username string `json:"username"`
	Kind     string `json:"kind,omitempty"` // ingest = 推流设备；浏览器参与者为空
	Tag      string `json:"tag,omitempty"`  // 设备标签
}

// ConfigFunc 取动态配置的生效值（环境变量 > 数据库 > 默认），由接入层注入。
type ConfigFunc func(ctx context.Context, name string) string

// ConfigKey 实现声明自己的配置键：接入层据此渲染管理后台表单与判定环境锁定。
type ConfigKey struct {
	Name     string   `json:"name"` // settings 键名（cfg_ 前缀存储），实现自定命名空间
	Env      string   `json:"env"`  // 对应环境变量（设置了则锁定为只读）
	Label    string   `json:"label"`
	Hint     string   `json:"hint"`
	Secret   bool     `json:"secret"`
	Optional bool     `json:"optional,omitempty"` // 非 Secret 时允许空（如 livekit_url 走同源代理）
	Pattern  string   `json:"pattern,omitempty"`  // 非空时管理端用此正则校验取值
	Group    string   `json:"group"`             // 管理后台分组
	Options  []string `json:"options,omitempty"` // 枚举可选值（管理后台渲染选择框）；空 = 自由文本
	Default  string   `json:"-"`                 // 环境与数据库都未设置时的兜底值，由实现声明
}

// Credentials 进房凭证。Engine 告诉前端用哪个客户端引擎与内核对话
// （信令无标准协议，前后端实现必须配套；前端按名字动态加载对应 engine）。
type Credentials struct {
	URL    string // 浏览器连接地址；空 = 由接入层推导同源信令代理地址
	Token  string
	Engine string // 客户端引擎名（前端注册表的键），当前唯一实现是 livekit
}

// Participant 房间参与者的精简信息。
type Participant struct {
	Identity string `json:"identity"`
	UID      int64  `json:"uid"`            // 归属用户 id（元数据透传；管理操作的目标就是它）
	Username string `json:"username"`       // 归属用户名（元数据透传，纯展示）
	Name     string `json:"name"`           // 内核侧显示名
	JoinedAt int64  `json:"joined_at"`      // Unix 秒
	Kind     string `json:"kind,omitempty"` // 参与者类别（内核元数据透传；ingest = 推流设备）
	Tag      string `json:"tag,omitempty"`  // 设备标签
}

// Provider 语音（房间）内核：签发进房凭证与房间管理。语音槽位与舞台槽位都建立在它之上。
type Provider interface {
	Name() string
	// JoinCredentials 为用户签发进入房间的凭证：identity 由 meta 的 UID+Tag 组成
	// （Tag 区分同账号多设备），meta 原样作为参与者元数据下发。
	// canPublish=false 表示用户被禁言（channel_gags），签发无发布权限的凭证。
	JoinCredentials(ctx context.Context, room string, meta Meta, canPublish bool) (Credentials, error)
	// RoomCounts 各房间在房人数（房间名 -> 人数）；错误视为内核不可达。
	RoomCounts(ctx context.Context) (map[string]int, error)
	ListParticipants(ctx context.Context, room string) ([]Participant, error)
	// RemoveParticipantsOf 把某用户移出房间，返回移除数量。
	// device 为空 = 该用户全部设备；非空 = 只移除该 identity（仍受 userID 归属约束，
	// 传来的 identity 不属于该用户时不移除任何人）。
	RemoveParticipantsOf(ctx context.Context, room string, userID int64, device string) (int, error)
	// MuteUserAudio 服务端禁言/解禁某用户全部设备。
	// 契约：禁言 = 禁止该用户的**全部媒体发布**（音频、摄像头、投屏一并没收），
	// 不只是音频——LiveKit 实现收走 CanPublish；纯音频内核丢弃全部上行即等效。
	// 新实现必须遵循同一语义，与 joinToken 按 canPublish=false 签发的进房凭证一致。
	// 用户不在房间时返回 ErrNoParticipant。
	MuteUserAudio(ctx context.Context, room string, userID int64, muted bool) error
	// SignalProxyUpstream 同源信令代理的上游地址；空 = 该内核不需要信令代理。
	SignalProxyUpstream(ctx context.Context) string
}

// ManagedRooms 是可选的独立房间能力。实例编号用于防止同名房间重建后沿用旧授权。
type ManagedRooms interface {
	Name() string
	OpenRoom(ctx context.Context, name string, limit, seconds int) (string, error)
	CloseRoom(ctx context.Context, name string) error
	RoomMatches(ctx context.Context, name, id string, limit int) (bool, error)
	RoomToken(ctx context.Context, room string, grant RoomGrant, ttl time.Duration) (string, error)
	// RoomSignal 返回 nil 时丢弃该帧，内核凭证不得下发。
	RoomSignal(data []byte, stun string) []byte
}

type RoomGrant struct {
	Identity     string   `json:"identity"`
	CanPublish   bool     `json:"can_publish"`
	CanSubscribe bool     `json:"can_subscribe"`
	Sources      []string `json:"sources"`
}

// SignalRewriter 可选能力：对上游下发的信令 binary 帧做内核特定改写
//（如改 ICE 服务器列表）。接入层在 SignalProxyUpstream 非空时走手写桥，
// 若实现本接口则对下游帧调用 RewriteDownstream；否则原样透传。
// 报文格式知识留在实现包，接入层不解析具体信令。
type SignalRewriter interface {
	RewriteDownstream(data []byte, clientSTUN string) []byte
}

// StageProvider 舞台内核：投屏/摄像头等视频能力，**包含全部语音能力**（内嵌 Provider）。
// 舞台槽位只接受本接口：纯语音内核不能被选作舞台线；
// 语音内核补齐视频能力时实现本接口即可上舞台线，视频专属方法届时加在这里。
type StageProvider interface {
	Provider
}

// IngestProvider 推流入口（WHIP 协议的硬编推流），可整体停用。
// 令牌是用户维度凭证（每用户一把，与实例、房间无关），房间在 WHIP URL 里；
// 入场判定在接入层做完（admitIngest），实例只认接入层出示的凭证。
type IngestProvider interface {
	Name() string
	// Enabled 推流入口是否可用；false 时推流相关接口整体停用。
	Enabled(ctx context.Context) bool
	// ProxyUpstream 同源推流代理的上游地址；空 = 该实现不需要推流代理（自己终结 /w 请求，见 WHIPServer）。
	ProxyUpstream(ctx context.Context) string
	// RevokeToken 掐断该令牌名下的全部进行会话（令牌重置时调用；幂等尽力）。
	RevokeToken(ctx context.Context, token string) error
}

// WHIPToken 解析 WHIP POST 的频道与令牌：路径 /w/{channel}（令牌在 Authorization: Bearer，
// bearer=true）或 /w/{channel}/{token}。会话收尾（/w/sessions/{rid}，非 POST）走 WHIPSessionRID。
func WHIPToken(r *http.Request) (channel, token string, bearer bool) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/w"), "/")
	channel, token, _ = strings.Cut(rest, "/")
	token, _, _ = strings.Cut(token, "/") // 防御多余路径段
	if token == "" && r.Method == http.MethodPost {
		return channel, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), true
	}
	return channel, token, false
}

// WHIPSessionRID 取 /w/sessions/{rid} 的会话资源 id（POST 应答 Location，客户端 PATCH/DELETE 打它）。
func WHIPSessionRID(r *http.Request) string {
	return strings.TrimPrefix(r.URL.Path, "/w/sessions/")
}

// WHIPServer 可选能力：进程内处理 WHIP 推流的 IngestProvider（ProxyUpstream 为空时
// 接入层把 /w 请求直接交给它；ProxyUpstream 非空则照常反代，实现可据配置在两者间切换）。
type WHIPServer interface {
	// ServeWHIP 处理一个 WHIP 请求（POST 建会话 / PATCH trickle / DELETE 结束）。
	// token 由接入层解析（POST 另支持 Bearer 头）：POST 时是推流令牌（频道由实现自 URL 取），
	// PATCH/DELETE 时是 POST 应答 Location 里的会话资源 id（/w/sessions/{rid}）。
	ServeWHIP(w http.ResponseWriter, r *http.Request, token string)
	// HasSession 该会话资源 id 是否归本实现。推流中途切换舞台实例时，
	// 接入层据此把收尾请求路由给会话归属方而不是当前选中实例。
	HasSession(rid string) bool
}
