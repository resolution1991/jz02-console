package main

import "strings"

// ModuleTab exposes a module's read-only destinations to the directory and
// sign-in return flow. Its key also identifies the module's ?tab= route.
type ModuleTab struct {
	Key   string
	Title string
}

var proxyTabs = []ModuleTab{
	{Key: "overview", Title: "运行状态"},
	{Key: "subscriptions", Title: "订阅与配置"},
	{Key: "nodes", Title: "节点"},
	{Key: "routing", Title: "分流规则"},
}

func validModuleTabs(tabs []ModuleTab) bool {
	seen := make(map[string]bool, len(tabs))
	for _, tab := range tabs {
		if !moduleID.MatchString(tab.Key) || seen[tab.Key] || strings.TrimSpace(tab.Title) == "" {
			return false
		}
		seen[tab.Key] = true
	}
	return true
}

type SiteNavigation struct {
	Page      string
	HasProxy  bool
	HasSakura bool
	HasDocker bool
	HasRelay  bool
	HasLED    bool
}

func moduleNavigation(page string) SiteNavigation {
	return SiteNavigation{Page: page, HasProxy: true, HasSakura: true, HasDocker: true, HasRelay: true, HasLED: true}
}

func (v pageView) Navigation() SiteNavigation {
	nav := SiteNavigation{Page: v.Page}
	for _, module := range v.Modules {
		switch module.Href {
		case ledModulePath:
			nav.HasLED = true
		case proxyModulePath:
			nav.HasProxy = true
		case sakuraModulePath:
			nav.HasSakura = true
		case relayModulePath:
			nav.HasRelay = true
		case dockerModulePath:
			nav.HasDocker = true
		}
	}
	return nav
}

func (proxyModuleView) Navigation() SiteNavigation {
	return moduleNavigation("proxy")
}

func (proxyModuleView) Tabs() []ModuleTab { return proxyTabs }

type directoryGroup struct {
	Title string
	Items []ModuleCard
}

func (m ModuleCard) Icon() string {
	switch m.Href {
	case ledModulePath:
		return "lamp"
	case proxyModulePath:
		return "network"
	case relayModulePath:
		return "port"
	case sakuraModulePath:
		return "antenna"
	case dockerModulePath:
		return "container"
	default:
		return "grid"
	}
}

func (v pageView) ModuleGroups() []directoryGroup {
	groups := []directoryGroup{{Title: "发布与访问服务"}, {Title: "终端上网"}, {Title: "容器与应用"}, {Title: "扩展模块"}}
	for _, module := range v.Modules {
		var index int
		switch module.Href {
		case relayModulePath, sakuraModulePath:
			index = 0
		case proxyModulePath:
			index = 1
		case dockerModulePath:
			index = 2
		default:
			index = 3
		}
		groups[index].Items = append(groups[index].Items, module)
	}
	var visible []directoryGroup
	for _, g := range groups {
		if len(g.Items) > 0 {
			visible = append(visible, g)
		}
	}
	return visible
}
