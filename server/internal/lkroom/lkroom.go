// LiveKit RoomService 管理：走 LiveKit server 的 Twirp HTTP API 移除房间参与者。
// 鉴权：每个请求注入带 RoomAdmin grant 的短时效 JWT。
package lkroom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	"github.com/twitchtv/twirp"

	"hearth/server/internal/rtc"
)

type Client struct {
	api    livekit.RoomService
	key    string
	secret string
}

// roomCtxKey 房间名经 context 传到 RoundTrip（LiveKit 要求 RoomAdmin grant 的 Room
// 与请求房间一致）。Client 是全 handler 共享的单例，不能用字段携带——并发请求会互踩。
type roomCtxKey struct{}
type manageRoomKey struct{}

func withRoom(ctx context.Context, room string) context.Context {
	return context.WithValue(ctx, roomCtxKey{}, room)
}

// NewClient apiURL 是 LiveKit server 的 Twirp 地址。
func NewClient(apiURL, key, secret string) *Client {
	c := &Client{key: key, secret: secret}
	c.api = livekit.NewRoomServiceJSONClient(apiURL, &http.Client{
		Timeout:   10 * time.Second,
		Transport: c, // 逐请求注入鉴权头
	})
	return c
}

// RoundTrip 为 Twirp 请求签发短时 JWT。建房和关房单独使用 RoomCreate 授权。
// LiveKit 校验管理员 grant 时要求 Room 与请求的房间一致，随请求体里的 room 签发。
func (c *Client) RoundTrip(req *http.Request) (*http.Response, error) {
	room, _ := req.Context().Value(roomCtxKey{}).(string)
	at := auth.NewAccessToken(c.key, c.secret)
	grant := &auth.VideoGrant{RoomAdmin: true, RoomList: true, Room: room}
	if req.Context().Value(manageRoomKey{}) != nil {
		grant = &auth.VideoGrant{RoomCreate: true}
	}
	at.SetVideoGrant(grant).SetValidFor(5 * time.Minute)
	tok, err := at.ToJWT()
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	return http.DefaultTransport.RoundTrip(req)
}

func (c *Client) OpenRoom(ctx context.Context, name string, limit, seconds int) (string, error) {
	room, err := c.api.CreateRoom(context.WithValue(ctx, manageRoomKey{}, true), &livekit.CreateRoomRequest{
		Name: name, MaxParticipants: uint32(limit), EmptyTimeout: uint32(seconds), DepartureTimeout: uint32(seconds),
	})
	if err != nil {
		return "", err
	}
	if room.Sid == "" || room.Name != name || room.MaxParticipants != uint32(limit) {
		return "", errors.New("内核未确认房间限制")
	}
	return room.Sid, nil
}

func (c *Client) RoomMatches(ctx context.Context, name, id string, limit int) (bool, error) {
	resp, err := c.api.ListRooms(ctx, &livekit.ListRoomsRequest{Names: []string{name}})
	if err != nil {
		return false, err
	}
	for _, r := range resp.Rooms {
		if r.Name == name && r.Sid == id && r.MaxParticipants == uint32(limit) {
			return true, nil
		}
	}
	return false, nil
}

func (c *Client) CloseRoom(ctx context.Context, name string) error {
	_, err := c.api.DeleteRoom(context.WithValue(ctx, manageRoomKey{}, true), &livekit.DeleteRoomRequest{Room: name})
	var e twirp.Error
	if errors.As(err, &e) && e.Code() == twirp.NotFound {
		return nil
	}
	return err
}

// RoomCounts 返回当前有人的房间与在房人数（房间名 -> 人数）。
func (c *Client) RoomCounts(ctx context.Context) (map[string]int, error) {
	resp, err := c.api.ListRooms(ctx, &livekit.ListRoomsRequest{})
	if err != nil {
		return nil, fmt.Errorf("列出房间失败: %w", err)
	}
	out := make(map[string]int, len(resp.Rooms))
	for _, r := range resp.Rooms {
		out[r.Name] = int(r.NumParticipants)
	}
	return out, nil
}

// Participant 房间参与者的精简信息（identity 规则 {用户名}-{设备标签}）。
type Participant struct {
	Identity string `json:"identity"`
	Name     string `json:"name"`
	JoinedAt int64  `json:"joined_at"` // Unix 秒
	Metadata string `json:"-"`         // 参与者元数据原文（hearth 自家发布者写的是 {"username","kind","tag"} JSON）
}

// ListParticipants 列出房间当前参与者。
func (c *Client) ListParticipants(ctx context.Context, room string) ([]Participant, error) {
	ctx = withRoom(ctx, room)
	resp, err := c.api.ListParticipants(ctx, &livekit.ListParticipantsRequest{Room: room})
	if err != nil {
		return nil, fmt.Errorf("列出参与者失败: %w", err)
	}
	out := make([]Participant, 0, len(resp.Participants))
	for _, p := range resp.Participants {
		out = append(out, Participant{Identity: p.Identity, Name: p.Name, JoinedAt: p.JoinedAt, Metadata: p.Metadata})
	}
	return out, nil
}

// RemoveParticipantsOf 把 room 里 identity 属于该用户的参与者移除（identity 规则见 rtc.Identity），
// device 非空时只移除该 identity（归属约束仍生效），返回移除数量。
func (c *Client) RemoveParticipantsOf(ctx context.Context, room string, userID int64, device string) (int, error) {
	ctx = withRoom(ctx, room)
	resp, err := c.api.ListParticipants(ctx, &livekit.ListParticipantsRequest{Room: room})
	if err != nil {
		return 0, fmt.Errorf("列出参与者失败: %w", err)
	}
	n := 0
	for _, p := range resp.Participants {
		if rtc.MatchesUser(p.Identity, userID) && (device == "" || p.Identity == device) {
			if _, err := c.api.RemoveParticipant(ctx, &livekit.RoomParticipantIdentity{
				Room:     room,
				Identity: p.Identity,
			}); err != nil {
				return n, fmt.Errorf("移除参与者 %s 失败: %w", p.Identity, err)
			}
			n++
		}
	}
	return n, nil
}

// MuteUserAudio 服务端禁言/解禁 room 里 identity 属于该用户的参与者
// （identity 规则同 RemoveParticipantsOf，对全部设备生效）。
// 契约见 rtc.Provider：禁言收走全部媒体发布（CanPublish=false 覆盖音频/摄像头/投屏），
// 数据通道（CanPublishData）一并收走——聊天与文件走数据通道，留着等于没禁，与进房票
// （lktoken.Sign）同源。通过 UpdateParticipant 改写发布权限实现：LiveKit 服务端会下架
// 其全部已发布轨道，且客户端无法自行重新发布（区别于仅静音轨道，后者客户端可自行取消）。
// 权限是整体替换语义（见 auth.VideoGrant.UpdateFromPermission），故从参与者当前权限
// （ParticipantInfo.Permission）出发只翻转这两位，避免误清 CanSubscribe 等。
//
// 推流设备（元数据 kind=ingest）走另一条路：禁言
// 直接把它移出房间。推流端没有信令通道，收走 CanPublish 会让 LiveKit 下架它已发布的全部
// 轨道，而解禁时它不会、也无从重新发布——推流端一路显示正常，观众永久黑屏。移出则会立刻
// 关掉推流端的 PeerConnection，推流软件按自己的重连策略重推；被禁言期间入场判定
// （admitIngest）本就 403，解禁后重推即恢复。解禁对推流设备无事可做，跳过。
// 该用户没有任何参与者在房间时返回 rtc.ErrNoParticipant。
func (c *Client) MuteUserAudio(ctx context.Context, room string, userID int64, muted bool) error {
	ctx = withRoom(ctx, room)
	resp, err := c.api.ListParticipants(ctx, &livekit.ListParticipantsRequest{Room: room})
	if err != nil {
		return fmt.Errorf("列出参与者失败: %w", err)
	}
	found := false
	for _, p := range resp.Participants {
		if !rtc.MatchesUser(p.Identity, userID) {
			continue
		}
		found = true
		if isIngest(p.Metadata) {
			if !muted {
				continue
			}
			if _, err := c.api.RemoveParticipant(ctx, &livekit.RoomParticipantIdentity{
				Room:     room,
				Identity: p.Identity,
			}); err != nil {
				return fmt.Errorf("移除推流参与者 %s 失败: %w", p.Identity, err)
			}
			continue
		}
		// p.Permission 是本响应新解码的对象，原地翻转安全；
		// nil 兜底与进房令牌（lktoken.Sign）的默认授权一致。
		perm := p.Permission
		if perm == nil {
			perm = &livekit.ParticipantPermission{CanSubscribe: true, CanPublish: true, CanPublishData: true}
		}
		perm.CanPublish = !muted
		perm.CanPublishData = !muted // 聊天与文件走数据通道，禁言不掐它等于没禁
		if _, err := c.api.UpdateParticipant(ctx, &livekit.UpdateParticipantRequest{
			Room:       room,
			Identity:   p.Identity,
			Permission: perm,
		}); err != nil {
			return fmt.Errorf("更新参与者 %s 权限失败: %w", p.Identity, err)
		}
	}
	if !found {
		return rtc.ErrNoParticipant
	}
	return nil
}

// isIngest 参与者元数据是否标记为推流设备（rtc.Meta.Kind）。元数据由 hearth 组好下发，
// 非 JSON 或无该字段一律按普通参与者处理。
func isIngest(metadata string) bool {
	var meta rtc.Meta
	if json.Unmarshal([]byte(metadata), &meta) != nil {
		return false
	}
	return meta.Kind == "ingest"
}
