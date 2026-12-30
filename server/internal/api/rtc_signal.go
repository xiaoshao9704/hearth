package api

import (
	"crypto/rand"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"hearth/server/internal/rtc"
	"hearth/server/internal/store"
)

var rtcIdentity = regexp.MustCompile("^[a-zA-Z0-9_.:-]{1,128}$")

type rtcTicket struct {
	uid                   int64
	digest, roomID, alias string
	grant                 rtc.RoomGrant
	expires               int64
}

// 票只在本进程活 15 秒，重启后需重新申请。每个身份只保留最新一张，升级时原子取走。
type rtcTicketCache struct {
	sync.Mutex
	tickets map[string]rtcTicket
}

func (c *rtcTicketCache) issue(t rtcTicket, limit int) string {
	c.Lock()
	defer c.Unlock()
	if c.tickets == nil {
		c.tickets = make(map[string]rtcTicket)
	}
	now := time.Now().UnixMilli()
	n := 0
	for key, old := range c.tickets {
		if old.expires <= now || old.roomID == t.roomID && (old.digest != t.digest || old.grant.Identity == t.grant.Identity) {
			delete(c.tickets, key)
		} else if old.roomID == t.roomID {
			n++
		}
	}
	if n >= limit || len(c.tickets) >= 4096 {
		return ""
	}
	token := "rtj1." + rand.Text() + rand.Text()
	c.tickets[rtcDigest(token)] = t
	return token
}

func (c *rtcTicketCache) lookup(token, alias string, consume bool) (rtcTicket, bool) {
	c.Lock()
	defer c.Unlock()
	key := rtcDigest(token)
	t, ok := c.tickets[key]
	if !ok || t.alias != alias || t.expires <= time.Now().UnixMilli() {
		return rtcTicket{}, false
	}
	if consume {
		delete(c.tickets, key)
	}
	return t, true
}

func (a *API) issueRTCTicket(w http.ResponseWriter, r *http.Request, app *store.RTCApp) {
	var grant rtc.RoomGrant
	if !decodeRTC(w, r, &grant) {
		return
	}
	if !rtcIdentity.MatchString(grant.Identity) || !rtcSources(grant.Sources) {
		writeErr(w, 400, "身份或媒体来源无效")
		return
	}
	if grant.CanPublish && len(grant.Sources) == 0 {
		grant.Sources = []string{"microphone"}
	}
	for _, s := range grant.Sources {
		if !slices.Contains(app.Sources, s) {
			writeErr(w, 403, "应用未授权该媒体来源")
			return
		}
	}
	if !grant.CanPublish {
		grant.Sources = nil
	}
	defer a.lockRTC(app.UserID)()
	if _, err := a.admitRTCApp(r.Context(), app.Digest); err != nil {
		writeErr(w, 401, "应用凭据已失效")
		return
	}
	room := a.findRTCRoom(w, r, app)
	if room == nil {
		return
	}
	p, ok := a.liveRTCRoom(w, r.Context(), room)
	if !ok {
		return
	}
	expires := min(time.Now().Add(15*time.Second).UnixMilli(), room.ExpiresAt)
	ticket := rtcTicket{app.UserID, app.Digest, room.ID, room.Alias, grant, expires}
	token := a.rtcTickets.issue(ticket, room.MaxParticipants)
	if token == "" {
		writeErr(w, 429, "待入会凭证数量已达上限")
		return
	}
	writeJSON(w, 200, map[string]any{"engine": p.Name(), "url": a.signalURL(r, room.Alias) + "/app",
		"token": token, "identity": grant.Identity, "room": room.Room, "expires_at": expires})
}

func (a *API) serveRTCSignal(w http.ResponseWriter, r *http.Request, inst *ProviderInstance, sub string) {
	w.Header().Set("Cache-Control", "no-store")
	validate := sub == "/app/rtc/validate" || sub == "/app/rtc/v1/validate"
	signal := sub == "/app/rtc" || sub == "/app/rtc/v1"
	if !a.rtcSignalSecure(r) || r.Method != "GET" || (!validate && !signal) ||
		signal != isWebSocketUpgrade(r) || r.URL.Path != "/providers/"+inst.Alias+sub {
		writeErr(w, 403, "信令请求无效")
		return
	}
	q := r.URL.Query()
	token := q.Get("access_token")
	if auth := r.Header.Get("Authorization"); auth != "" {
		if token != "" || !strings.HasPrefix(auth, "Bearer ") {
			writeErr(w, 401, "需要入会凭证")
			return
		}
		token = BearerToken(r)
	}
	// publish 参数会让内核在 identity 后追加后缀，不能让客户端改变身份。
	if q.Has("publish") || q.Get("reconnect") == "1" {
		writeErr(w, 403, "请使用新的入会凭证")
		return
	}
	t, ok := a.rtcTickets.lookup(token, inst.Alias, !validate)
	if !ok {
		writeErr(w, 401, "入会凭证无效或已过期")
		return
	}
	unlock := sync.OnceFunc(a.lockRTC(t.uid))
	defer unlock()
	ctx := r.Context()
	app, err := a.admitRTCApp(ctx, t.digest)
	if err != nil {
		writeErr(w, 401, "应用凭据已失效")
		return
	}
	room, err := a.st.RTCRoom(ctx, app, t.roomID, "")
	if err != nil || room.Alias != inst.Alias || a.instance(inst.Alias) != inst {
		writeErr(w, 404, "房间不存在")
		return
	}
	p, ok := a.liveRTCRoom(w, ctx, room)
	if !ok {
		return
	}
	ttl := time.Until(time.UnixMilli(t.expires))
	if ttl <= 0 {
		writeErr(w, 401, "入会凭证已过期")
		return
	}
	if validate {
		w.WriteHeader(200)
		return
	}
	jwt, err := p.RoomToken(ctx, room.Room, t.grant, ttl)
	if err != nil {
		writeErr(w, 503, "签发入会凭证失败")
		return
	}
	q.Del("access_token")
	q.Del("reconnect")
	q.Del("sid")
	r.URL.RawQuery = q.Encode()
	r.Header.Set("Authorization", "Bearer "+jwt)
	stun := a.dynVal(ctx, "client_stun_servers")
	// 上游握手结束前与撤销、关房互斥，不能把锁持有到整个媒体会话结束。
	ready := func() bool {
		defer unlock()
		if _, err := a.admitRTCApp(ctx, t.digest); err != nil {
			writeErr(w, 401, "应用凭据已失效")
			return false
		}
		if _, ok := a.liveRTCRoom(w, ctx, room); !ok {
			return false
		}
		if time.Now().UnixMilli() >= t.expires {
			writeErr(w, 401, "入会凭证已过期")
			return false
		}
		return true
	}
	a.bridgeSignal(w, r, inst.Voice.SignalProxyUpstream(ctx), "/providers/"+inst.Alias+"/app", func(b []byte) []byte { return p.RoomSignal(b, stun) }, ready)
}
