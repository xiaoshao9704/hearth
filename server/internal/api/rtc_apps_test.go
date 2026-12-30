package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	gorilla "github.com/gorilla/websocket"
	"github.com/livekit/protocol/livekit"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"google.golang.org/protobuf/proto"
	"nhooyr.io/websocket"

	"hearth/server/internal/rtc"
	"hearth/server/internal/rtc/rtctest"
	"hearth/server/internal/store"
)

const appsURL = "/api/account/rtc-apps"
const roomsURL = "/api/v1/rtc/rooms"
const createBody = `{"name":"测试","namespace":"demo-app","max_participants":2,"expires_in_days":7}`
const roomBody = `{"request_id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","max_participants":2,"ttl_seconds":3600}`
const grantBody = `{"identity":"alice","can_publish":true,"can_subscribe":true,"sources":["microphone"]}`

type rtcResult struct {
	App                                    store.RTCApp
	Apps                                   []store.RTCApp
	Token, Engine, URL, Identity, Room, ID string
	Expires                                int64 `json:"expires_at"`
}

func rtcCall(t *testing.T, h http.Handler, method, path, token, body string, want int) rtcResult {
	t.Helper()
	if !strings.HasPrefix(path, "http") {
		path = "https://hearth.example.com" + path
	}
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != want {
		t.Fatalf("%s %s 状态 %d，预期 %d", method, req.URL.Path, rec.Code, want)
	}
	var result rtcResult
	if want != 204 && want < 300 {
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("凭据响应允许缓存")
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
	}
	return result
}

func TestRTCAppCredentials(t *testing.T) {
	maskProviderEnv(t)
	a, path := testAPIWithDB(t)
	ctx := t.Context()
	h := a.Router()
	other := adminToken(t, a)
	user, err := a.st.CreateUser(ctx, "alice", "x")
	if err != nil {
		t.Fatal(err)
	}
	session, err := a.st.CreateSession(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if r := rtcCall(t, h, "GET", appsURL, session, "", 200); r.Apps == nil || len(r.Apps) != 0 {
		t.Fatal("新账号应返回空数组")
	}
	for _, bad := range []string{
		strings.Replace(createBody, "demo-app", "XZ", 1),
		strings.Replace(createBody, "days\":7", "days\":366", 1),
		strings.Replace(createBody, "participants\":2", "participants\":17", 1),
		strings.Replace(createBody, "}", `,"sources":["screen_share_audio"]}`, 1),
		createBody + "{}",
	} {
		rtcCall(t, h, "POST", appsURL, session, bad, 400)
	}
	result := rtcCall(t, h, "POST", appsURL, session, createBody, 201)
	app := result.App
	if app.ID == "" || !slices.Equal(app.Sources, []string{"microphone"}) || app.ExpiresAt-app.CreatedAt != 7*86400000 {
		t.Fatal("应用默认值错误")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var digest string
	if err := db.QueryRow("SELECT digest FROM rtc_apps WHERE id = ?", app.ID).Scan(&digest); err != nil || digest != rtcDigest(result.Token) {
		t.Fatal("应用摘要错误")
	}
	list := doReq(t, h, "GET", appsURL, session, nil)
	if strings.Contains(list.Body.String(), digest) || strings.Contains(list.Body.String(), "token") || strings.Contains(list.Body.String(), result.Token) {
		t.Fatal("列表泄漏凭据")
	}
	if len(rtcCall(t, h, "GET", appsURL, other, "", 200).Apps) != 0 {
		t.Fatal("管理员可见其他账号应用")
	}
	pathApp := appsURL + "/" + app.ID
	rtcCall(t, h, "POST", pathApp+"/rotate", other, "", 404)
	rtcCall(t, h, "DELETE", pathApp, other, "", 404)
	rtcCall(t, h, "GET", appsURL, result.Token, "", 401)
	rtcCall(t, h, "POST", roomsURL, session, roomBody, 401)
	rtcCall(t, h, "POST", "http://hearth.example.com"+roomsURL, result.Token, roomBody, 403)
	req := httptest.NewRequest("POST", "https://hearth.example.com"+roomsURL, nil)
	req.Header.Set("Origin", "https://another.example.com")
	req.Header.Set("Authorization", "Bearer "+result.Token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatal("跨源请求应被拒绝")
	}
	if err := a.st.SetUserDisabled(ctx, user.ID, true); err != nil {
		t.Fatal(err)
	}
	rtcCall(t, h, "POST", roomsURL, result.Token, roomBody, 401)
	if err := a.st.SetUserDisabled(ctx, user.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE rtc_apps SET expires_at = 1"); err != nil {
		t.Fatal(err)
	}
	rtcCall(t, h, "POST", roomsURL, result.Token, roomBody, 401)
	if err := a.st.SetUserRole(ctx, user.ID, store.RoleGuest); err != nil {
		t.Fatal(err)
	}
	session, err = a.st.CreateSession(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	rtcCall(t, h, "POST", appsURL, session, createBody, 403)
	if _, err := a.st.DeleteUser(ctx, user.ID, 1); err != nil {
		t.Fatal(err)
	}
	if apps, err := a.st.RTCApps(ctx, user.ID); err != nil || len(apps) != 0 {
		t.Fatal("删除账号后有残留应用")
	}
}

func TestRTCAppSDK(t *testing.T) {
	rtctest.Relay(t)
	a, _, _ := stageAPI(t)
	h := a.Router()
	a.RegisterProxies(h)
	srv := httptest.NewTLSServer(h)
	defer srv.Close()

	// SDK 从全局拨号器读取 TLS 配置，只信任当前回环服务的临时证书。
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	prev := gorilla.DefaultDialer
	d := *prev
	d.Proxy = nil
	d.TLSClientConfig = &tls.Config{RootCAs: roots}
	gorilla.DefaultDialer = &d
	defer func() { gorilla.DefaultDialer = prev }()

	session := adminToken(t, a)
	app := rtcCall(t, h, "POST", appsURL, session, createBody, 201)
	room := rtcCall(t, h, "POST", roomsURL, app.Token, roomBody, 200)
	path := roomsURL + "/" + room.ID
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	received := make(chan string, 2)
	failed := make(chan error, 6)
	peers := make([]*lksdk.Room, 0, 2)
	for _, name := range []string{"alice", "bob"} {
		other := "alice"
		if name == "alice" {
			other = "bob"
		}
		ticket := rtcCall(t, h, "POST", srv.URL+path+"/tokens", app.Token, strings.Replace(grantBody, "alice", name, 1), 200)
		if ticket.URL != "wss"+strings.TrimPrefix(srv.URL, "https")+"/providers/lkembed/app" {
			t.Fatal("SDK 地址不符")
		}
		cb := lksdk.NewRoomCallback()
		cb.OnTrackPublished = func(pub *lksdk.RemoteTrackPublication, rp *lksdk.RemoteParticipant) {
			if rp.Identity() != other || pub.Source() != livekit.TrackSource_MICROPHONE || pub.Kind() != lksdk.TrackKindAudio {
				t.Errorf("%s 收到了非预期轨道", name)
				return
			}
			if err := pub.SetSubscribed(true); err != nil {
				failed <- err
			}
		}
		cb.OnTrackSubscribed = func(track *webrtc.TrackRemote, pub *lksdk.RemoteTrackPublication, rp *lksdk.RemoteParticipant) {
			if rp.Identity() != other || pub.Source() != livekit.TrackSource_MICROPHONE ||
				!strings.EqualFold(track.Codec().MimeType, webrtc.MimeTypeOpus) || track.Codec().ClockRate != 48000 {
				t.Errorf("%s 收到了非预期订阅", name)
				return
			}
			go func() {
				_ = track.SetReadDeadline(time.Now().Add(10 * time.Second))
				for range 3 {
					packet, _, err := track.ReadRTP()
					if err != nil {
						failed <- err
						return
					}
					if !bytes.Equal(packet.Payload, append([]byte{0xf8, 0xff, 0xfe}, other...)) {
						t.Errorf("%s 收到的 RTP 负载错误", name)
						return
					}
				}
				received <- name
			}()
		}
		peer := lksdk.NewRoom(cb)
		if err := peer.JoinWithContextAndToken(ctx, ticket.URL, ticket.Token,
			lksdk.WithDisableRegionDiscovery(), lksdk.WithAutoSubscribe(false),
			lksdk.WithConnectTimeout(5*time.Second), lksdk.WithICETransportPolicy(webrtc.ICETransportPolicyRelay)); err != nil {
			t.Fatalf("%s 入会失败: %v", name, err)
		}
		defer peer.Disconnect()
		peers = append(peers, peer)
		if peer.LocalParticipant.Identity() != name || peer.Name() != room.Room {
			t.Fatal("SDK 参与者或房间不符")
		}
		rtcCall(t, h, "GET", srv.URL+"/providers/lkembed/app/rtc/validate", ticket.Token, "", 401)
	}
	for _, peer := range peers {
		track, err := lksdk.NewLocalSampleTrack(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := peer.LocalParticipant.PublishTrack(track, &lksdk.TrackPublicationOptions{Name: "audio", Source: livekit.TrackSource_MICROPHONE}); err != nil {
			t.Fatal(err)
		}
		payload := append([]byte{0xf8, 0xff, 0xfe}, peer.LocalParticipant.Identity()...)
		go func() {
			tick := time.NewTicker(20 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-tick.C:
					if err := track.WriteSample(media.Sample{Data: payload, Duration: 20 * time.Millisecond}, nil); err != nil {
						failed <- err
						return
					}
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	got := map[string]bool{}
	for len(got) < 2 {
		select {
		case name := <-received:
			got[name] = true
		case err := <-failed:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatalf("双向 RTP 超时，已收到 %v", got)
		}
	}
	for _, peer := range peers {
		if peer.ConnectionState() != lksdk.ConnectionStateConnected {
			t.Fatal("关房前 SDK 已断开")
		}
	}
	rtcCall(t, h, "DELETE", path, app.Token, "", 204)
	cancel()
	_, voice := a.voiceInstance(t.Context())
	if rooms, err := voice.RoomCounts(t.Context()); err != nil || len(rooms) != 0 {
		t.Fatal("清场后内核仍有房间")
	}
	deadline := time.Now().Add(5 * time.Second)
	for _, peer := range peers {
		for peer.ConnectionState() != lksdk.ConnectionStateDisconnected {
			if time.Now().After(deadline) {
				t.Fatal("关房后 SDK 未断开")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func TestRTCRoomLifecycle(t *testing.T) {
	a, _, _ := stageAPI(t)
	ctx := t.Context()
	h := a.Router()
	a.RegisterProxies(h)
	srv := httptest.NewTLSServer(h)
	defer srv.Close()
	session := adminToken(t, a)
	app := rtcCall(t, h, "POST", appsURL, session, createBody, 201)
	other := rtcCall(t, h, "POST", appsURL, session, createBody, 201)
	alias, voice := a.voiceInstance(ctx)
	stage, _ := a.stageInstance(ctx)
	if alias != AliasLkembed || stage != alias {
		t.Fatal("默认语音和舞台实例变化")
	}
	kernel := voice.(rtc.ManagedRooms)
	rtcCall(t, h, "POST", roomsURL, app.Token, strings.Replace(roomBody, "participants\":2", "participants\":3", 1), 403)
	rtcCall(t, h, "POST", roomsURL, app.Token, strings.Replace(roomBody, "3600", "0", 1), 400)
	responses := make(chan *httptest.ResponseRecorder, 4)
	for range cap(responses) {
		go func() {
			req := httptest.NewRequest("POST", srv.URL+roomsURL, strings.NewReader(roomBody))
			req.Header.Set("Authorization", "Bearer "+app.Token)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			responses <- rec
		}()
	}
	var room rtcResult
	for range cap(responses) {
		rec := <-responses
		var got rtcResult
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.ID == "" || room.ID != "" && room.ID != got.ID {
			t.Fatalf("并发幂等失败，状态 %d", rec.Code)
		}
		room = got
	}
	if room.ID == "" || channelNameRe.MatchString(room.Room) {
		t.Fatal("房间标识未隔离")
	}
	path := roomsURL + "/" + room.ID
	if got := rtcCall(t, h, "POST", roomsURL, app.Token, roomBody, 200); got.ID != room.ID || got.Room != room.Room || got.Expires != room.Expires {
		t.Fatal("重复创建结果不一致")
	}
	rtcCall(t, h, "POST", roomsURL, app.Token, strings.Replace(roomBody, "3600", "3599", 1), 409)
	rtcCall(t, h, "GET", path, app.Token, "", 200)
	rtcCall(t, h, "GET", path, other.Token, "", 404)
	rtcCall(t, h, "DELETE", path, other.Token, "", 404)
	rtcCall(t, h, "POST", path+"/tokens", other.Token, grantBody, 404)
	rtcCall(t, h, "POST", path+"/tokens", app.Token, strings.Replace(grantBody, "microphone", "camera", 1), 403)
	rtcCall(t, h, "POST", path+"/tokens", app.Token, strings.Replace(grantBody, "alice", "", 1), 400)
	rtcCall(t, h, "POST", "/api/token", session, `{"channel":"`+room.Room+`"}`, 404)
	rtcCall(t, h, "POST", "/api/channels", session, `{"name":"`+room.Room+`"}`, 400)
	rtcCall(t, h, "POST", "/providers/lkembed/w/"+room.Room, app.Token, "", 404)
	issue := func(token string) rtcResult {
		t.Helper()
		ticket := rtcCall(t, h, "POST", srv.URL+path+"/tokens", token, grantBody, 200)
		if ticket.Engine != "livekit" || ticket.URL != "wss"+strings.TrimPrefix(srv.URL, "https")+"/providers/lkembed/app" ||
			ticket.Identity != "alice" || ticket.Room != room.Room || ticket.Expires > time.Now().UnixMilli()+15000 || ticket.Expires < time.Now().UnixMilli()+13000 {
			t.Fatal("入会响应错误")
		}
		return ticket
	}
	a.cfg.RTCSignalOrigin = "https://app.example.org:8443"
	browserOrigin := a.cfg.RTCSignalOrigin
	dial := func(ticket rtcResult, extra string, want int) *websocket.Conn {
		t.Helper()
		timeout, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		conn, resp, err := websocket.Dial(timeout, ticket.URL+"/rtc?protocol=15&sdk=go&access_token="+url.QueryEscape(ticket.Token)+extra, &websocket.DialOptions{HTTPClient: srv.Client(), HTTPHeader: http.Header{"Origin": {browserOrigin}}})
		if resp == nil || resp.StatusCode != want || (want == 101) != (err == nil) {
			t.Fatalf("信令握手预期 %d，实际错误 %v", want, err)
		}
		return conn
	}
	expired := issue(app.Token)
	a.rtcTickets.Lock()
	key := rtcDigest(expired.Token)
	stale := a.rtcTickets.tickets[key]
	stale.expires = time.Now().Add(-time.Second).UnixMilli()
	a.rtcTickets.tickets[key] = stale
	a.rtcTickets.Unlock()
	dial(expired, "", 401)
	old := issue(app.Token)
	first := issue(app.Token)
	dial(old, "", 401)
	validate := doReq(t, h, "GET", srv.URL+"/providers/lkembed/app/rtc/validate", first.Token, nil)
	if validate.Code != 200 {
		t.Fatalf("校验入会票失败 %d", validate.Code)
	}
	browserOrigin = "https://unlisted.example.org"
	dial(first, "", 403)
	browserOrigin = a.cfg.RTCSignalOrigin
	dial(first, "&publish=other", 403)
	conn := dial(first, "", 101)
	defer conn.CloseNow()
	read, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, raw, err := conn.Read(read)
	if err != nil {
		t.Fatal(err)
	}
	var msg livekit.SignalResponse
	if err := proto.Unmarshal(raw, &msg); err != nil {
		t.Fatal(err)
	}
	join := msg.GetJoin()
	perm := join.GetParticipant().GetPermission()
	if join.GetRoom().GetName() != room.Room || join.GetRoom().GetMaxParticipants() != 2 || join.GetParticipant().GetIdentity() != "alice" ||
		!perm.GetCanPublish() || !perm.GetCanSubscribe() || perm.GetCanPublishData() || perm.GetCanUpdateMetadata() ||
		!slices.Equal(perm.GetCanPublishSources(), []livekit.TrackSource{livekit.TrackSource_MICROPHONE}) {
		t.Fatal("内核房间或参与者权限错误")
	}
	dial(first, "", 401)
	bob := rtcCall(t, h, "POST", srv.URL+path+"/tokens", app.Token, `{"identity":"bob","can_subscribe":true}`, 200)
	second := dial(bob, "", 101)
	defer second.CloseNow()
	if _, _, err := second.Read(read); err != nil {
		t.Fatal(err)
	}
	third := rtcCall(t, h, "POST", srv.URL+path+"/tokens", app.Token, `{"identity":"charlie","can_subscribe":true}`, 200)
	full, _, err := websocket.Dial(read, third.URL+"/rtc?protocol=15&sdk=go", &websocket.DialOptions{HTTPClient: srv.Client(), HTTPHeader: http.Header{"Authorization": {"Bearer " + third.Token}}})
	if err == nil {
		defer full.CloseNow()
		_, data, err := full.Read(read)
		var response livekit.SignalResponse
		if err == nil && proto.Unmarshal(data, &response) == nil && response.GetJoin() != nil {
			t.Fatal("第三人超限入会")
		}
	}
	if read.Err() != nil {
		t.Fatal("超限连接未及时拒绝")
	}
	if ps, err := voice.ListParticipants(ctx, room.Room); err != nil || len(ps) != 2 {
		t.Fatal("房间人数错误")
	}
	pending := issue(app.Token)
	rotated := rtcCall(t, h, "POST", appsURL+"/"+app.App.ID+"/rotate", session, "", 200)
	rtcCall(t, h, "GET", path, app.Token, "", 401)
	dial(pending, "", 401)
	pending = issue(rotated.Token)
	rtcCall(t, h, "DELETE", path, rotated.Token, "", 204)
	rtcCall(t, h, "DELETE", path, rotated.Token, "", 204)
	dial(pending, "", 410)
	rtcCall(t, h, "POST", roomsURL, rotated.Token, roomBody, 410)
	if ok, err := kernel.RoomMatches(ctx, room.Room, join.Room.Sid, 2); err != nil || ok {
		t.Fatal("删除后内核仍有房间")
	}
	room = rtcCall(t, h, "POST", roomsURL, other.Token, roomBody, 200)
	path = roomsURL + "/" + room.ID
	pending = issue(other.Token)
	rtcCall(t, h, "DELETE", appsURL+"/"+other.App.ID, session, "", 204)
	dial(pending, "", 401)
	if counts, err := voice.RoomCounts(ctx); err != nil || len(counts) != 0 {
		t.Fatal("撤销后房间未清理")
	}
	room = rtcCall(t, h, "POST", roomsURL, rotated.Token, strings.Replace(roomBody, "aaaa-4aaa", "bbbb-4aaa", 1), 200)
	path = roomsURL + "/" + room.ID
	pending = issue(rotated.Token)
	if err := kernel.CloseRoom(ctx, room.Room); err != nil {
		t.Fatal(err)
	}
	dial(pending, "", 410)
	if counts, err := voice.RoomCounts(ctx); err != nil || len(counts) != 0 {
		t.Fatal("旧票导致房间重建")
	}
	room = rtcCall(t, h, "POST", roomsURL, rotated.Token, strings.Replace(strings.Replace(roomBody, "aaaa-4aaa", "cccc-4aaa", 1), "3600", "1", 1), 200)
	time.Sleep(time.Until(time.UnixMilli(room.Expires)) + time.Millisecond)
	rtcCall(t, h, "POST", roomsURL+"/"+room.ID+"/tokens", rotated.Token, grantBody, 410)
	a.reapRTCRooms(ctx, "")
	if counts, err := voice.RoomCounts(ctx); err != nil || len(counts) != 0 {
		t.Fatal("房间超时后未回收")
	}
}
