package api

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

var appSignalPath = regexp.MustCompile("^/providers/[^/]+/app/rtc(/v1)?(/validate)?$")

// 额外来源仅可用短票握手或校验，不能用应用凭据管理房间。
func (a *API) rtcSignalSecure(r *http.Request) bool {
	if len(r.Header.Values("Origin")) > 1 {
		return false
	}
	if rtcSecure(r) {
		return true
	}
	origin := r.Header.Get("Origin")
	if requestScheme(r) != "https" || origin == "" || origin != a.cfg.RTCSignalOrigin || strings.ContainsAny(origin, "*,") {
		return false
	}
	u, err := url.Parse(origin)
	return err == nil && u.Hostname() != "" && u.User == nil && origin == "https://"+u.Host
}
