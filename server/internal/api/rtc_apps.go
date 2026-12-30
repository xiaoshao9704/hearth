package api

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"hearth/server/internal/store"
)

var rtcNamespace = regexp.MustCompile("^[a-z0-9-]{3,32}$")
var rtcID = regexp.MustCompile("^[0-9a-f]{32}$")

func rtcDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func rtcSources(sources []string) bool {
	for i, s := range sources {
		if s != "microphone" && s != "camera" && s != "screen_share" || slices.Contains(sources[:i], s) {
			return false
		}
	}
	return true
}

func decodeRTC(w http.ResponseWriter, r *http.Request, v any) bool {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err != nil || d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		writeErr(w, 400, "请求格式错误")
		return false
	}
	return true
}

func (a *API) listRTCApps(w http.ResponseWriter, r *http.Request) {
	apps, err := a.st.RTCApps(r.Context(), userFrom(r).ID)
	if err != nil {
		writeErr(w, 500, "读取应用失败")
		return
	}
	writeJSON(w, 200, map[string]any{"apps": apps})
}

func (a *API) createRTCApp(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name      string   `json:"name"`
		Namespace string   `json:"namespace"`
		Max       int      `json:"max_participants"`
		Sources   []string `json:"sources"`
		Days      int      `json:"expires_in_days"`
	}
	if !decodeRTC(w, r, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if len(req.Sources) == 0 {
		req.Sources = []string{"microphone"}
	}
	if req.Name == "" || utf8.RuneCountInString(req.Name) > 64 || !rtcNamespace.MatchString(req.Namespace) ||
		req.Max < 2 || req.Max > 16 || req.Days < 1 || req.Days > 365 || !rtcSources(req.Sources) {
		writeErr(w, 400, "请检查应用名称、命名空间、人数、媒体来源和有效期")
		return
	}
	ctx, uid := r.Context(), userFrom(r).ID
	defer a.lockRTC(uid)()
	apps, err := a.st.RTCApps(ctx, uid)
	if err != nil {
		writeErr(w, 500, "读取应用失败")
		return
	}
	if len(apps) >= 8 {
		writeErr(w, 429, "每个账号最多保留 8 个应用，请先撤销不用的应用")
		return
	}
	token := "rta1." + rand.Text() + rand.Text()
	now := time.Now()
	app := &store.RTCApp{
		ID: randHex(16), UserID: uid, Digest: rtcDigest(token),
		Name: req.Name, Namespace: req.Namespace, MaxParticipants: req.Max, Sources: req.Sources,
		CreatedAt: now.UnixMilli(), ExpiresAt: now.Add(time.Duration(req.Days) * 24 * time.Hour).UnixMilli(),
	}
	if a.st.InsertRTCApp(ctx, app) != nil {
		writeErr(w, 500, "创建应用失败")
		return
	}
	writeJSON(w, 201, map[string]any{"app": app, "token": token})
}

func (a *API) changeRTCApp(w http.ResponseWriter, r *http.Request) {
	ctx, uid, id := r.Context(), userFrom(r).ID, chi.URLParam(r, "id")
	if !rtcID.MatchString(id) {
		writeErr(w, 404, "应用不存在")
		return
	}
	var token, digest string
	if r.Method == http.MethodPost {
		token = "rta1." + rand.Text() + rand.Text()
		digest = rtcDigest(token)
	}
	defer a.lockRTC(uid)()
	err := a.st.ChangeRTCApp(ctx, uid, id, digest, time.Now().UnixMilli())
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, 404, "应用不存在或已过期")
		return
	}
	if err != nil {
		writeErr(w, 500, "更改应用失败")
		return
	}
	if digest == "" {
		// 删除摘要已阻止所有新入场，关房失败由周期回收重试。
		a.reapRTCRooms(ctx, id)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	app, err := a.st.RTCAppByDigest(ctx, digest)
	if err != nil {
		writeErr(w, 500, "读取应用失败，请重新轮换")
		return
	}
	writeJSON(w, 200, map[string]any{"app": app, "token": token})
}

func rtcNoStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func rtcSecure(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	return requestScheme(r) == "https" && (origin == "" || strings.EqualFold(origin, "https://"+r.Host))
}
