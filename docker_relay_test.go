package main

import (
	"net/url"
	"testing"
)

func TestContainerMappingDraft(t *testing.T) {
	d := dockerDetail{dockerContainer: dockerContainer{Name: "photo", State: "running", Ports: []dockerPort{
		{ContainerPort: 8080, Protocol: "tcp"}, {ContainerPort: 8080, Protocol: "tcp"}, {ContainerPort: 53, Protocol: "udp"},
	}}, Addresses: []string{"172.17.0.2", "8.8.8.8", "::1"}}
	entries := d.RelayEndpoints()
	if len(entries) != 1 || entries[0].Address != "172.17.0.2:8080" {
		t.Fatal(entries)
	}
	dest, err := url.Parse(entries[0].Href)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := dockerRouteDraft(dest.Query())
	if !ok || got != (relayRoute{Name: "photo", TargetIP: "172.17.0.2", TargetPort: 8080}) {
		t.Fatal(got, ok)
	}
	d.State = "exited"
	if len(d.RelayEndpoints()) != 0 {
		t.Fatal("stopped container offered a live address")
	}
	app := console{modules: []ModuleCard{{Href: relayModulePath, Tabs: relayTabs}}}
	if got := app.signInDestination(dest.RequestURI() + "&token=private"); got != dest.RequestURI() {
		t.Fatal(got)
	}
	const setup = "/modules/port-relay?tab=routes&next=setup"
	if got := app.signInDestination(setup); got != setup {
		t.Fatal(got)
	}
}
