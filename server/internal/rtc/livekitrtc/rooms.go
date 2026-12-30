package livekitrtc

import (
	"context"
	"errors"
	"time"

	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	"google.golang.org/protobuf/proto"

	"hearth/server/internal/rtc"
)

func (p *Provider) OpenRoom(ctx context.Context, name string, limit, seconds int) (string, error) {
	return p.client(ctx).OpenRoom(ctx, name, limit, seconds)
}

func (p *Provider) CloseRoom(ctx context.Context, name string) error {
	return p.client(ctx).CloseRoom(ctx, name)
}

func (p *Provider) RoomMatches(ctx context.Context, name, id string, limit int) (bool, error) {
	return p.client(ctx).RoomMatches(ctx, name, id, limit)
}

func (p *Provider) RoomToken(ctx context.Context, room string, g rtc.RoomGrant, ttl time.Duration) (string, error) {
	if ttl <= 0 || g.CanPublish && len(g.Sources) == 0 {
		return "", errors.New("无效的房间授权")
	}
	no := false
	grant := &auth.VideoGrant{RoomJoin: true, Room: room, CanPublish: &g.CanPublish, CanSubscribe: &g.CanSubscribe,
		CanPublishSources: g.Sources, CanPublishData: &no, CanUpdateOwnMetadata: &no}
	return auth.NewAccessToken(p.cfg(ctx, "livekit_api_key"), p.cfg(ctx, "livekit_api_secret")).
		SetVideoGrant(grant).SetIdentity(g.Identity).SetValidFor(ttl).ToJWT()
}

// 内核会主动下发续签 JWT。应用只能持有同源入会票，否则可绕过房间关闭与应用撤销检查。
func (p *Provider) RoomSignal(data []byte, stun string) []byte {
	var msg livekit.SignalResponse
	if proto.Unmarshal(data, &msg) != nil || msg.GetRefreshToken() != "" || msg.GetRoomMoved() != nil {
		return nil
	}
	return rewriteSignalFrame(data, stun)
}
