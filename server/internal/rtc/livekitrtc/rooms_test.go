package livekitrtc

import (
	"context"
	"testing"
	"time"

	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	"google.golang.org/protobuf/proto"

	"hearth/server/internal/rtc"
)

func TestRoomGrantAndRefresh(t *testing.T) {
	p := New(func(context.Context, string) string { return "change-me" })
	for _, publish := range []bool{false, true} {
		g := rtc.RoomGrant{Identity: "bob", CanPublish: publish, CanSubscribe: !publish}
		if publish {
			g.Sources = []string{"camera", "screen_share"}
		}
		token, err := p.RoomToken(t.Context(), "rtc.demo.room", g, 15*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		verifier, err := auth.ParseAPIToken(token)
		if err != nil {
			t.Fatal(err)
		}
		_, claims, err := verifier.Verify("change-me")
		if err != nil {
			t.Fatal(err)
		}
		v := claims.Video
		if claims.Identity != "bob" || v.Room != "rtc.demo.room" || !v.RoomJoin || v.RoomCreate || v.RoomList || v.RoomAdmin ||
			v.GetCanSubscribe() == publish || v.GetCanPublish() != publish || v.GetCanPublishData() || v.GetCanUpdateOwnMetadata() ||
			v.GetCanPublishSource(livekit.TrackSource_MICROPHONE) || v.GetCanPublishSource(livekit.TrackSource_SCREEN_SHARE_AUDIO) ||
			v.GetCanPublishSource(livekit.TrackSource_CAMERA) != publish || v.GetCanPublishSource(livekit.TrackSource_SCREEN_SHARE) != publish {
			t.Fatal("授权与请求不一致")
		}
	}
	for _, msg := range []*livekit.SignalResponse{
		{Message: &livekit.SignalResponse_RefreshToken{RefreshToken: "change-me"}},
		{Message: &livekit.SignalResponse_RoomMoved{RoomMoved: &livekit.RoomMovedResponse{Token: "change-me"}}},
	} {
		raw, err := proto.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		if p.RoomSignal(raw, "none") != nil {
			t.Fatal("独立房间下发了内核凭证")
		}
		if p.RewriteDownstream(raw, "none") == nil {
			t.Fatal("普通频道信令被过滤")
		}
	}
}
