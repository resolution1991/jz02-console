package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// The independently managed local services can be restarted or unavailable separately.
func (m relayModule) readDependencies(ctx context.Context, v *relayView) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var reads sync.WaitGroup
	if (v.Tab == "overview" || v.Tab == "lan") && v.State.Link == nil && m.linkSocket != "" {
		reads.Add(1)
		go func() {
			defer reads.Done()
			state, err := m.call(ctx, relayRequest{Action: "link_status"})
			if err == nil && state.OK {
				v.State.Link = state.Link
			}
		}()
	}
	if (v.Tab == "overview" || v.Tab == "setup") && m.sakuraSocket != "" {
		reads.Add(1)
		go func() {
			defer reads.Done()
			state, err := (sakuraModule{socket: m.sakuraSocket}).call(ctx, sakuraRequest{Action: "status"})
			if err == nil && state.OK {
				v.Sakura = &state
			}
		}()
	}
	reads.Wait()
}

func (v relayView) Routes() []relayRoute {
	if v.State.LAN != nil {
		return v.State.LAN.Routes
	}
	return v.State.Config.Routes
}

func (v relayView) CanRemoveRoute() bool {
	return len(v.Routes()) > 1 || (!v.State.Configured && v.State.LAN != nil && !v.State.LAN.Enabled && !v.State.LAN.Busy())
}

func relayReturnTo(s string) string {
	switch s {
	case "lan", "setup":
		return s
	}
	return ""
}

type relayNext struct{ Label, Href, Status string }

func (v relayView) ProxyConflict() bool {
	return v.Tab == "uplink" && strings.Contains(v.Error, "网络代理")
}

// A measured listener takes precedence over separately sampled Wi-Fi state.
func (v relayView) WiFiStep() string {
	if v.State.LAN != nil && v.State.LAN.ListeningAddress() != "" {
		return "listening"
	}
	link := v.State.Link
	switch {
	case link == nil:
		return "unknown"
	case link.SavedSSID == "":
		return "setup"
	case link.ActiveMode == "lte":
		return "connect"
	case link.ActiveMode != "lan" && link.ActiveMode != "wifi":
		return "unknown"
	case link.SSID == "" || link.SSID != link.SavedSSID:
		return "unknown"
	case link.IP == "":
		return "dhcp"
	default:
		return "connected"
	}
}

func (v relayView) LANNext() relayNext {
	lan := v.State.LAN
	wifi := v.WiFiStep()
	switch {
	case !v.State.OK || lan == nil:
		return relayNext{"检查局域网服务", relayModulePath + "?tab=lan", "状态未取得"}
	case len(v.Routes()) == 0:
		return relayNext{"添加第一条映射", relayModulePath + "?tab=routes&next=lan#new-route", "待添加服务"}
	case lan.ListeningAddress() != "":
		return relayNext{"查看局域网地址", relayModulePath + "?tab=lan#lan-addresses", "正在监听"}
	case wifi == "setup":
		return relayNext{"设置上游 Wi-Fi", relayModulePath + "?tab=uplink&next=lan#wifi", "待设置 Wi-Fi"}
	case wifi == "connect":
		return relayNext{"连接已保存的 Wi-Fi", relayModulePath + "?tab=uplink&next=lan#wifi", "已保存 Wi-Fi 尚未连接"}
	case wifi == "unknown" || wifi == "dhcp":
		return relayNext{"检查 Wi-Fi 上联", relayModulePath + "?tab=uplink&next=lan#wifi", "上联待确认"}
	case lan.AuthorizationMismatch():
		return relayNext{"重新授权当前 Wi-Fi", relayModulePath + "?tab=lan#lan-service", "授权与配置不匹配"}
	case lan.Phase == "error":
		return relayNext{"查看监听异常", relayModulePath + "?tab=lan#lan-service", "监听异常"}
	case !lan.Busy():
		return relayNext{"设置并启动监听", relayModulePath + "?tab=lan#lan-service", "监听已停止"}
	default:
		return relayNext{"查看监听状态", relayModulePath + "?tab=lan#lan-service", lan.PhaseLabel()}
	}
}

func (v relayView) PublicNext() relayNext {
	switch {
	case !v.State.OK:
		return relayNext{"检查本机转发服务", relayModulePath + "?tab=setup", "状态未取得"}
	case len(v.Routes()) == 0:
		return relayNext{"添加第一条映射", relayModulePath + "?tab=routes&next=setup#new-route", "待添加服务"}
	case v.Sakura == nil:
		return relayNext{"检查 SakuraFrp 客户端", sakuraModulePath, "客户端状态未知"}
	case !v.Sakura.Configured:
		return relayNext{"配置 SakuraFrp 隧道", sakuraModulePath + "?tab=config", "待配置隧道"}
	case v.Sakura.Active != "active":
		return relayNext{"查看并启动客户端", sakuraModulePath, "客户端" + v.Sakura.ActiveLabel()}
	case !v.State.Configured:
		return relayNext{"连接公网网关", relayModulePath + "?tab=setup#gateway", "待配置网关"}
	case v.State.Active != "active":
		return relayNext{"查看本机转发服务", relayModulePath + "?tab=setup#edge-service", "本机转发" + v.ActiveLabel()}
	default:
		return relayNext{"查看网关文件和地址", relayModulePath + "?tab=setup#edge-files", "待从外网验证"}
	}
}

func (v relayView) MapCount() string {
	if !v.State.OK {
		return "未知"
	}
	return fmt.Sprintf("%d 条", len(v.Routes()))
}
