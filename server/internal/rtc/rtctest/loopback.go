// Package rtctest 只供回环媒体测试使用。
package rtctest

import (
	"crypto/rand"
	"net"
	"testing"

	"github.com/livekit/livekit-server/pkg/config"
	"github.com/pion/turn/v5"
	"github.com/pion/webrtc/v4"
)

var loopback = net.IPv4(127, 0, 0, 1)

// Loopback 在内嵌服务读取配置前调用。默认配置是全局变量，使用它的测试不可并行。
func Loopback(t *testing.T) {
	t.Helper()
	t.Setenv("LKEMBED_PUBLIC_IP", loopback.String())
	t.Setenv("LKEMBED_EXTRA_IPS", "")
	old := config.DefaultConfig.RTC
	t.Cleanup(func() { config.DefaultConfig.RTC = old })
	config.DefaultConfig.RTC.EnableLoopbackCandidate = true
	config.DefaultConfig.RTC.IPs.Includes = []string{loopback.String() + "/32"}
}

// Relay 给没有回环候选开关的 Go SDK 提供仅限本机的 TURN，并阻止内核下发默认公网 STUN。
func Relay(t *testing.T) {
	t.Helper()
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: loopback})
	if err != nil {
		t.Fatal(err)
	}
	const user, realm = "alice", "example.com"
	password := rand.Text()
	key := turn.GenerateAuthKey(user, realm, password)
	srv, err := turn.NewServer(turn.ServerConfig{
		Realm: realm,
		AuthHandler: func(r *turn.RequestAttributes) (string, []byte, bool) {
			return user, key, r.Username == user
		},
		PacketConnConfigs: []turn.PacketConnConfig{{
			PacketConn:            pc,
			RelayAddressGenerator: &turn.RelayAddressGeneratorStatic{RelayAddress: loopback, Address: loopback.String()},
			PermissionHandler:     func(_ net.Addr, peer net.IP) bool { return peer.IsLoopback() },
		}},
	})
	if err != nil {
		pc.Close()
		t.Fatal(err)
	}
	prev := config.DefaultConfig.RTC.TURNServers
	t.Cleanup(func() {
		config.DefaultConfig.RTC.TURNServers = prev
		srv.Close()
	})
	config.DefaultConfig.RTC.TURNServers = []config.TURNServer{{
		Host: loopback.String(), Port: pc.LocalAddr().(*net.UDPAddr).Port, Protocol: "udp", Username: user, Credential: password,
	}}
}

func Settings() webrtc.SettingEngine {
	var se webrtc.SettingEngine
	se.SetIncludeLoopbackCandidate(true)
	se.SetIPFilter(net.IP.IsLoopback)
	se.SetRemoteIPFilter(net.IP.IsLoopback)
	return se
}
