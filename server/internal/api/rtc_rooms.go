package api

import (
	"context"
	"errors"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"hearth/server/internal/rtc"
	"hearth/server/internal/store"
)

var rtcRequestID = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")

func (a *API) lockRTC(uid int64) func() {
	m := &a.rtcLocks[uid%int64(len(a.rtcLocks))]
	m.Lock()
	return m.Unlock
}

func (a *API) rtcRequest(handle func(http.ResponseWriter, *http.Request, *store.RTCApp)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !rtcSecure(r) {
			writeErr(w, 403, "应用接口仅支持同源 HTTPS")
			return
		}
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer rta1.") || len(r.Header.Values("Authorization")) != 1 {
			writeErr(w, 401, "需要应用凭据")
			return
		}
		app, err := a.admitRTCApp(r.Context(), rtcDigest(BearerToken(r)))
		if err != nil {
			writeErr(w, 401, "应用凭据无效或已过期")
			return
		}
		if id := chi.URLParam(r, "id"); id != "" && !rtcID.MatchString(id) {
			writeErr(w, 404, "房间不存在")
			return
		}
		handle(w, r, app)
	}
}

func (a *API) createRTCRoom(w http.ResponseWriter, r *http.Request, app *store.RTCApp) {
	var req struct {
		RequestID string `json:"request_id"`
		Max       int    `json:"max_participants"`
		TTL       int    `json:"ttl_seconds"`
	}
	if !decodeRTC(w, r, &req) {
		return
	}
	req.RequestID = strings.ToLower(req.RequestID)
	if !rtcRequestID.MatchString(req.RequestID) || req.TTL < 1 || req.TTL > 86400 || req.Max < 2 {
		writeErr(w, 400, "请求标识、人数或有效期无效")
		return
	}
	if req.Max > app.MaxParticipants {
		writeErr(w, 403, "超过应用人数上限")
		return
	}
	ctx := r.Context()
	defer a.lockRTC(app.UserID)()
	if _, err := a.admitRTCApp(ctx, app.Digest); err != nil {
		writeErr(w, 401, "应用凭据已失效")
		return
	}
	existing, err := a.st.RTCRoom(ctx, app, "", req.RequestID)
	if err == nil {
		if existing.MaxParticipants != req.Max || existing.TTLSeconds != req.TTL {
			writeErr(w, 409, "同一请求标识的参数不一致")
			return
		}
		if _, ok := a.liveRTCRoom(w, ctx, existing); ok {
			writeJSON(w, 200, existing)
		}
		return
	}
	if !errors.Is(err, store.ErrNotFound) {
		writeErr(w, 500, "查询房间失败")
		return
	}
	now := time.Now()
	open, recent, err := a.st.RTCRoomCounts(ctx, app.UserID, now.Add(-24*time.Hour).UnixMilli())
	if err != nil {
		writeErr(w, 500, "查询配额失败")
		return
	}
	if open >= 8 || recent >= 256 {
		writeErr(w, 429, "已达到账号房间限额")
		return
	}
	alias, voice := a.voiceInstance(ctx)
	p, ok := voice.(rtc.ManagedRooms)
	if !ok {
		writeErr(w, 503, "语音实例不支持独立房间")
		return
	}
	id := randHex(16)
	// 点号不在普通频道名的字符集内。命名空间可重名，隔离不依赖用户输入。
	room := &store.RTCRoom{
		ID: id, AppID: app.ID, UserID: app.UserID, RequestID: req.RequestID,
		Room: "rtc." + app.Namespace + "." + id, Alias: alias,
		MaxParticipants: req.Max, TTLSeconds: req.TTL, State: store.RTCOpening, CreatedAt: now.UnixMilli(),
		ExpiresAt: min(app.ExpiresAt, now.Add(time.Duration(req.TTL)*time.Second).UnixMilli()),
	}
	if err := a.st.InsertRTCRoom(ctx, room); err != nil {
		writeErr(w, 500, "登记房间失败")
		return
	}
	room.InstanceID, err = p.OpenRoom(ctx, room.Room, req.Max, req.TTL)
	if err != nil || time.Now().UnixMilli() >= room.ExpiresAt || a.st.SetRTCRoomState(ctx, room, store.RTCActive) != nil {
		a.closeRTCRoom(context.WithoutCancel(ctx), room)
		writeErr(w, 503, "创建房间失败")
		return
	}
	writeJSON(w, 200, room)
}

func (a *API) findRTCRoom(w http.ResponseWriter, r *http.Request, app *store.RTCApp) *store.RTCRoom {
	room, err := a.st.RTCRoom(r.Context(), app, chi.URLParam(r, "id"), "")
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, 404, "房间不存在")
		return nil
	}
	if err != nil {
		writeErr(w, 500, "查询房间失败")
		return nil
	}
	return room
}

// 禁止用入会操作隐式建房。选择器变化、内核重启丢房、同名实例替换均不能继承旧授权。
func (a *API) liveRTCRoom(w http.ResponseWriter, ctx context.Context, room *store.RTCRoom) (rtc.ManagedRooms, bool) {
	if room.State != store.RTCActive || time.Now().UnixMilli() >= room.ExpiresAt {
		writeErr(w, 410, "房间已关闭或过期")
		return nil, false
	}
	alias, voice := a.voiceInstance(ctx)
	p, ok := voice.(rtc.ManagedRooms)
	if !ok || alias != room.Alias {
		writeErr(w, 503, "原语音实例不可用")
		return nil, false
	}
	found, err := p.RoomMatches(ctx, room.Room, room.InstanceID, room.MaxParticipants)
	if err != nil {
		writeErr(w, 503, "无法确认房间状态")
		return nil, false
	}
	if time.Now().UnixMilli() >= room.ExpiresAt || !found {
		a.closeRTCRoom(ctx, room)
		writeErr(w, 410, "原房间已失效")
		return nil, false
	}
	return p, true
}

func (a *API) getRTCRoom(w http.ResponseWriter, r *http.Request, app *store.RTCApp) {
	defer a.lockRTC(app.UserID)()
	if _, err := a.admitRTCApp(r.Context(), app.Digest); err != nil {
		writeErr(w, 401, "应用凭据已失效")
		return
	}
	room := a.findRTCRoom(w, r, app)
	if room == nil {
		return
	}
	if _, ok := a.liveRTCRoom(w, r.Context(), room); ok {
		writeJSON(w, 200, room)
	}
}

func (a *API) deleteRTCRoom(w http.ResponseWriter, r *http.Request, app *store.RTCApp) {
	defer a.lockRTC(app.UserID)()
	if _, err := a.admitRTCApp(r.Context(), app.Digest); err != nil {
		writeErr(w, 401, "应用凭据已失效")
		return
	}
	room := a.findRTCRoom(w, r, app)
	if room == nil {
		return
	}
	if err := a.closeRTCRoom(r.Context(), room); err != nil {
		writeErr(w, 503, "关闭房间失败，请稍后重试")
		return
	}
	w.WriteHeader(204)
}

func (a *API) closeRTCRoom(ctx context.Context, room *store.RTCRoom) error {
	if room.State == store.RTCClosed {
		return nil
	}
	if room.State != store.RTCClosing {
		if err := a.st.SetRTCRoomState(ctx, room, store.RTCClosing); err != nil {
			return err
		}
	}
	inst := a.instance(room.Alias)
	if inst == nil {
		return errors.New("原语音实例不可用")
	}
	p, ok := inst.Voice.(rtc.ManagedRooms)
	if !ok {
		return errors.New("实例不支持关房")
	}
	if err := p.CloseRoom(ctx, room.Room); err != nil {
		return err
	}
	return a.st.SetRTCRoomState(ctx, room, store.RTCClosed)
}

func (a *API) reapRTCRooms(ctx context.Context, appID string) {
	rooms, err := a.st.StaleRTCRooms(ctx, time.Now().UnixMilli(), appID)
	if err != nil {
		log.Print("读取过期房间失败")
		return
	}
	for i := range rooms {
		if ctx.Err() != nil {
			return
		}
		room := &rooms[i]
		// 指定应用时由撤销入口持锁。
		var unlock func()
		if appID == "" {
			unlock = a.lockRTC(room.UserID)
		}
		err := a.closeRTCRoom(ctx, room)
		if unlock != nil {
			unlock()
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			log.Print("关闭应用房间失败，将重试")
		}
	}
}

func (a *API) RunRTCRoomCleanup(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		a.reapRTCRooms(ctx, "")
		if err := a.st.PurgeRTCRooms(ctx, time.Now().Add(-24*time.Hour).UnixMilli()); err != nil && ctx.Err() == nil {
			log.Print("清理已关闭房间记录失败")
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
