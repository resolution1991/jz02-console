package main

import (
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

type dockerRelayEndpoint struct {
	Address string
	Href    string
}

// Build drafts from inspected container addresses and declared TCP ports. Host
// bindings can disappear when the radio switches between AP and station mode.
func (d dockerDetail) RelayEndpoints() []dockerRelayEndpoint {
	if d.State != "running" {
		return nil
	}
	var endpoints []dockerRelayEndpoint
	var tcpPorts []int
	for _, p := range d.Ports {
		if p.Protocol == "tcp" && relayValidPort(p.ContainerPort) && !slices.Contains(tcpPorts, p.ContainerPort) {
			tcpPorts = append(tcpPorts, p.ContainerPort)
		}
	}
	slices.Sort(tcpPorts)
	name := d.Name
	if len(name) > 48 { // Docker names consist of ASCII characters.
		name = strings.TrimRight(name[:48], "-_.")
	}
	for _, addr := range d.Addresses {
		for _, port := range tcpPorts {
			if ip, err := netip.ParseAddr(addr); err == nil && ip.Is4() && ip.IsPrivate() && dockerName.MatchString(name) {
				route := relayRoute{Name: name, TargetIP: ip.String(), TargetPort: port}
				endpoints = append(endpoints, dockerRelayEndpoint{Address: addr + ":" + strconv.Itoa(port), Href: dockerDraftURL(route) + "#new-route"})
			}
		}
	}
	return endpoints
}

func dockerRouteDraft(q url.Values) (relayRoute, bool) {
	addr, err := netip.ParseAddr(q.Get("target_ip"))
	port, portErr := strconv.Atoi(q.Get("target_port"))
	name := q.Get("name")
	if q.Get("src") != "docker" || err != nil || !addr.Is4() || !addr.IsPrivate() ||
		portErr != nil || !relayValidPort(port) || len(name) > 48 || !dockerName.MatchString(name) {
		return relayRoute{}, false
	}
	return relayRoute{Name: name, TargetIP: addr.String(), TargetPort: port}, true
}

func dockerDraftURL(draft relayRoute) string {
	q := url.Values{"tab": {"routes"}, "src": {"docker"}, "name": {draft.Name},
		"target_ip": {draft.TargetIP}, "target_port": {strconv.Itoa(draft.TargetPort)}}
	return relayModulePath + "?" + q.Encode()
}
