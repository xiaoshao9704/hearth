package api

import (
	"net/http/httptest"
	"testing"
)

func TestRTCSignalOrigin(t *testing.T) {
	a := new(API)
	a.cfg.CORSOrigin = "https://console.example.org"
	const app = "https://app.example.org:8443"
	for _, path := range []string{"/rtc", "/rtc/v1", "/rtc/validate", "/rtc/v1/validate"} {
		r := httptest.NewRequest("GET", "https://rtc.example.org/providers/lkembed/app"+path, nil)
		r.Header.Set("Origin", app)
		a.cfg.RTCSignalOrigin = ""
		if a.rtcSignalSecure(r) {
			t.Fatal("默认不允许跨站")
		}
		a.cfg.RTCSignalOrigin = app
		if !a.rtcSignalSecure(r) || rtcSecure(r) || a.corsOrigin(r) != app {
			t.Fatal("信令与控制接口来源未隔离")
		}
		for _, v := range []string{"null", "https://app.example.org", "https://app.example.org.evil.example:8443", "http://app.example.org:8443", "*"} {
			r.Header.Set("Origin", v)
			if a.rtcSignalSecure(r) {
				t.Fatal("来源不匹配")
			}
		}
		r.Header.Set("Origin", app)
		r.Header.Add("Origin", app)
		if a.rtcSignalSecure(r) {
			t.Fatal("重复来源")
		}
	}
	r := httptest.NewRequest("POST", "https://rtc.example.org/api/v1/rtc/rooms", nil)
	r.Header.Set("Origin", app)
	if a.corsOrigin(r) == app || rtcSecure(r) {
		t.Fatal("控制接口跨站")
	}
}
