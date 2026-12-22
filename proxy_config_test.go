package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const sampleProxyYAML = `
mixed-port: 8910
allow-lan: true
mode: global
external-controller: 0.0.0.0:9090
external-ui-url: https://launch.invalid/unused.zip
geox-url:
  geoip: http://192.168.69.1/inert
interface-name: wlan0
ipv6: true
tun:
  enable: true
dns:
  listen: 0.0.0.0:53
  nameserver: [192.168.69.1]
listeners:
  - { name: unintended, type: mixed, port: 8898 }
proxies:
  - name: First
    type: ss
    server: 198.18.34.3
    port: 443
    cipher: aes-128-gcm
    password: fixture-only
    interface_name: wlan0
    routing-mark: 777
proxy-providers:
  Test provider:
    type: inline
    payload:
      - { name: Second, type: socks5, server: 198.18.34.4, port: 1080 }
proxy-groups:
  - { name: Original, type: select, proxies: [First], use: [Test provider] }
rule-providers:
  Domain set:
    type: inline
    behavior: domain
    payload: ["+.example.net"]
rules:
  - RULE-SET,Domain set,Original
  - IP-CIDR,198.18.35.0/24,DIRECT,no-resolve
  - MATCH,Original
`

const sampleProtocolYAML = `
proxies:
  - { name: SS, type: ss, server: 198.18.34.2, port: 433, cipher: aes-128-gcm, password: fixture-only }
  - { name: VMess, type: vmess, server: 198.18.34.2, port: 433, uuid: b3885acd-6463-4ae8-bda8-062efc1ec7e9, alterId: 0, cipher: auto }
  - { name: VLESS, type: vless, server: 198.18.34.2, port: 433, uuid: b3885acd-6463-4ae8-bda8-062efc1ec7e9, tls: true }
  - { name: Trojan, type: trojan, server: 198.18.34.2, port: 433, password: fixture-only }
  - { name: Hy2, type: hysteria2, server: 198.18.34.2, port: 433, password: fixture-only }
  - { name: TUIC, type: tuic, server: 198.18.34.2, port: 433, uuid: b3885acd-6463-4ae8-bda8-062efc1ec7e9, password: fixture-only }
  - { name: AnyTLS, type: anytls, server: 198.18.34.2, port: 433, password: fixture-only }
  - name: WG
    type: wireguard
    server: 198.18.34.2
    port: 433
    ip: 10.21.0.2
    private-key: YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXoxMjM0NTY=
    public-key: MTIzNDU2YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXo=
rules:
  - IP-CIDR,198.18.35.2/32,DIRECT,no-resolve
  - MATCH,JZ02-代理
`

const sampleGeoYAML = `
geo-auto-update: true
geodata-mode: true
geox-url: { geoip: https://invalid.example.com/geoip.dat, geosite: https://invalid.example.com/geosite.dat }
rule-providers:
  local-geo:
    type: inline
    behavior: classical
    payload:
      - GEOIP,CN
      - GEOSITE,cn
rules:
  - GEOIP,CN,DIRECT,no-resolve
  - GEOSITE,cn,DIRECT
  - AND,((DOMAIN-SUFFIX,example.org),(GEOIP,CN)),DIRECT
  - RULE-SET,local-geo,DIRECT
  - MATCH,REJECT
`

func TestProxyCompileKeepsControlledFakeIPMode(t *testing.T) {
	source := `
dns:
  enhanced-mode: fake-ip
  fake-ip-range: 192.168.69.1/24
  fake-ip-ttl: 600
  nameserver: [https://dns.invalid/dns-query]
  fake-ip-filter: ["+.*"]
  listen: 0.0.0.0:53
rules:
  - MATCH,DIRECT
`
	candidate, err := compileProxyConfig(t.Context(), []byte(source), proxyOptions{Fallback: "keep"})
	if err != nil {
		t.Fatal(err)
	}
	var config proxyObject
	if err := json.Unmarshal(candidate.Config, &config); err != nil {
		t.Fatal(err)
	}
	dns := config["dns"].(map[string]any)
	if candidate.Meta.DNSMode != "fake-ip" || dns["enhanced-mode"] != "fake-ip" ||
		dns["fake-ip-range"] != "198.18.0.1/16" || dns["fake-ip-ttl"] != float64(1) ||
		dns["listen"] != "0.0.0.0:15353" || dns["nameserver"].([]any)[0] != "system" {
		t.Fatalf("unexpected canonical fake-ip configuration: %v", dns)
	}
	for _, domain := range dns["fake-ip-filter"].([]any) {
		if domain == "+.*" {
			t.Fatal("subscription-supplied fake-ip filter was retained")
		}
	}
}

func TestProxyCompilePreservesLargeSubscription(t *testing.T) {
	makeYAML := func(count int) []byte {
		var data strings.Builder
		data.WriteString("proxies:\n")
		for i := 0; i < count; i++ {
			fmt.Fprintf(&data, "  - {name: Node-%d, type: socks5, server: 192.0.2.10, port: 1080}\n", i)
		}
		data.WriteString("rules:\n  - MATCH,DIRECT\n")
		return []byte(data.String())
	}
	candidate, err := compileProxyConfig(t.Context(), makeYAML(proxyMaxNodes), proxyOptions{Fallback: "keep"})
	if err != nil {
		t.Fatal(err)
	}
	if candidate.Meta.Nodes != proxyMaxNodes || candidate.Meta.NodeNames[proxyMaxNodes-1] != fmt.Sprintf("Node-%d", proxyMaxNodes-1) {
		t.Fatalf("large subscription lost nodes")
	}
	if _, err = compileProxyConfig(t.Context(), makeYAML(proxyMaxNodes+1), proxyOptions{Fallback: "keep"}); err == nil {
		t.Fatal("compiler accepted more than the configured node limit")
	}
}

func TestProxyCompileAggregateCapacity(t *testing.T) {
	var source strings.Builder
	source.WriteString("proxies:\n")
	for i := range proxyMaxNodes {
		fmt.Fprintf(&source, "  - {name: region-a-node-%03d, type: socks5, server: 192.0.2.10, port: 1080, udp: true}\n", i)
	}
	source.WriteString("proxy-groups:\n")
	for i := range proxyMaxGroups {
		fmt.Fprintf(&source, "  - name: region-group-%03d\n    type: select\n    proxies:\n", i)
		for j := range 16 {
			fmt.Fprintf(&source, "      - region-a-node-%03d\n", (i+j)%proxyMaxNodes)
		}
	}
	source.WriteString("rules:\n")
	mainRules := proxyMaxRules/2 - 2 // Reserve the fallback and one extra rule.
	for i := range mainRules {
		fmt.Fprintf(&source, "  - DOMAIN-SUFFIX,primary-%05d.region-a.routing-test.example.net,region-group-000\n", i)
	}
	source.WriteString("  - MATCH,DIRECT\nrule-providers:\n")
	index := 0
	for i := range proxyMaxRuleProviders {
		fmt.Fprintf(&source, "  provider-%03d:\n    type: inline\n    behavior: classical\n    payload:\n", i)
		for index < (i+1)*(proxyMaxRules/2)/proxyMaxRuleProviders {
			fmt.Fprintf(&source, "      - DOMAIN-SUFFIX,provider-%05d.region-b.routing-test.example.org\n", index)
			index++
		}
	}
	raw := []byte(source.String())
	if len(raw) <= 512<<10 {
		t.Fatal("test input does not exceed the old capacity")
	}
	opts := proxyOptions{ExtraRules: "DOMAIN,extra.example.org,DIRECT"}
	candidate, err := compileProxyConfig(t.Context(), raw, opts)
	if err != nil {
		t.Fatal(err)
	}
	if candidate.Meta.Nodes != 512 || candidate.Meta.RuleCount != 12000 ||
		len(candidate.Meta.Groups) != 97 || len(candidate.Config) <= 512<<10 {
		t.Fatal("compiled config did not preserve the larger data set")
	}
	opts.ExtraRules += "\nDOMAIN,one-rule-too-many.example.org,DIRECT"
	if _, err := compileProxyConfig(t.Context(), raw, opts); !errors.Is(err, errProxyRuleLimit) {
		t.Fatalf("aggregate provider and extra rule limit not enforced: %v", err)
	}
	tooManyGroups := strings.Replace(source.String(), "rules:\n",
		"  - {name: group-over-limit, type: select, proxies: [DIRECT]}\nrules:\n", 1)
	if _, err := compileProxyConfig(t.Context(), []byte(tooManyGroups), proxyOptions{}); err == nil {
		t.Fatal("compiler accepted more than the configured group limit")
	}
}

func TestProxyCapacityIncludesEffectiveFallback(t *testing.T) {
	rules := make([]string, proxyMaxRules)
	for i := range rules {
		rules[i] = "DOMAIN,fixture.example.org,DIRECT"
	}
	if _, _, err := makeProxyRules(rules, proxyOptions{}); !errors.Is(err, errProxyRuleLimit) {
		t.Fatalf("extra generated fallback was not counted: %v", err)
	}
	rules[len(rules)-1] = "MATCH,DIRECT"
	if prepared, _, err := makeProxyRules(rules, proxyOptions{}); err != nil || len(prepared) != proxyMaxRules {
		t.Fatalf("existing fallback should count exactly once: %v", err)
	}
}

func TestProxySourceLimitIncludesWhitespace(t *testing.T) {
	source := bytes.Repeat([]byte(" "), proxyImportLimit+1)
	copy(source, "rules: ['MATCH,DIRECT']")
	if _, err := decodeProxyYAML(source); err == nil {
		t.Fatal("oversized YAML should be rejected before whitespace trimming")
	}
}

type proxyTestPadding struct{}

func (proxyTestPadding) Read(buf []byte) (int, error) {
	for i := range buf {
		buf[i] = ' '
	}
	return len(buf), nil
}

func TestProxyWorkerIPCFrameLimit(t *testing.T) {
	const request = `{"yaml":"rules: ['MATCH,DIRECT']","options":{}}`
	for _, tc := range []struct {
		name string
		size int
		fail bool
	}{
		{"accepts limit", proxyWorkerLimit, false},
		{"rejects excess padding", proxyWorkerLimit + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := io.MultiReader(strings.NewReader(request), io.LimitReader(proxyTestPadding{}, int64(tc.size-len(request))))
			var output bytes.Buffer
			if err := runProxyPrepare(input, &output); err != nil {
				t.Fatal(err)
			}
			var result struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(output.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if (result.Error != "") != tc.fail {
				t.Fatalf("IPC frame size %d returned incompatible status: %q", tc.size, result.Error)
			}
		})
	}
}

func TestProxyCompileEnforcesRouterConfig(t *testing.T) {
	candidate, err := compileProxyConfig(t.Context(), []byte(sampleProxyYAML), proxyOptions{
		Fallback: "proxy", PreferredNode: "Second", ExtraRules: "DOMAIN,local.example.org,DIRECT\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	var config proxyObject
	if err := json.Unmarshal(candidate.Config, &config); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"mixed-port", "port", "allow-lan", "external-controller", "external-ui-url", "geox-url", "tun"} {
		if _, exists := config[key]; exists {
			t.Fatalf("unmanaged setting was carried into runtime: %s", key)
		}
	}
	dns := config["dns"].(map[string]any)
	listener := config["listeners"].([]any)[0].(map[string]any)
	if config["mode"] != "rule" || config["ipv6"] != false || config["interface-name"] != "wwan0" ||
		dns["listen"] != "0.0.0.0:15353" || dns["enhanced-mode"] != "redir-host" ||
		listener["type"] != "tproxy" || listener["listen"] != "127.0.0.1" || listener["port"] != float64(17895) ||
		listener["udp"] != true {
		t.Fatal("transparent defaults were not applied")
	}
	proxy := config["proxies"].([]any)[0].(map[string]any)
	if proxy["interface_name"] != nil || proxy["routing-mark"] != nil {
		t.Fatal("node overrode router network parameters")
	}
	groups := config["proxy-groups"].([]any)
	builtin := groups[len(groups)-1].(map[string]any)
	if builtin["name"] != proxyDefaultGroup || builtin["default-selected"] != "Second" || builtin["empty-fallback"] != "REJECT" {
		t.Fatal("preferred node is not applied to fallback group")
	}
	rules, err := proxyStrings(config["rules"].([]any), 10)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rules, []string{"DOMAIN,local.example.org,DIRECT", "RULE-SET,Domain set,Original",
		"IP-CIDR,198.18.35.0/24,DIRECT,no-resolve", "MATCH," + proxyDefaultGroup}) {
		t.Fatalf("wrong rule precedence: %v", rules)
	}
	if candidate.Meta.Nodes != 2 || candidate.Meta.RuleCount != 5 || candidate.Meta.Fallback != proxyDefaultGroup ||
		!slices.Equal(candidate.Meta.NodeNames, []string{"First", "Second"}) ||
		!slices.Equal(candidate.Meta.Protocols, []string{"socks5", "ss"}) {
		t.Fatalf("unexpected nonsecret summary: %+v", candidate.Meta)
	}
}

func TestProxyCompileRejectsUnsafeOrAmbiguousInputs(t *testing.T) {
	cases := []struct {
		name, raw string
		options   proxyOptions
	}{
		{name: "invalid YAML", raw: "proxies: [keep-test-credential"},
		{name: "ambiguous keys", raw: "rules: [MATCH,DIRECT]\nrules: [MATCH,REJECT]"},
		{name: "extra document", raw: "rules: ['MATCH,DIRECT']\n---\nrules: ['MATCH,REJECT']"},
		{name: "alias", raw: "hidden: &secret keep-test-credential\nrules: [*secret]"},
		{name: "nested ASN rules", raw: "rules: ['AND,((DOMAIN,example.org),(IP-ASN,13335)),DIRECT']"},
		{name: "ASN provider", raw: "rules: ['MATCH,DIRECT']\nrule-providers:\n  geo: {type: inline, behavior: classical, payload: ['SRC-IP-ASN,13335']}"},
		{name: "ASN rule alias", raw: "rules: ['GEOASN,13335,DIRECT']"},
		{name: "provider file access", raw: "proxy-providers: {node: {type: file, path: /etc/keep-test-credential}}"},
		{name: "borrowed TLS key", raw: "proxies: [{name: test, type: trojan, private-key: /etc/keep-test-credential}]"},
		{name: "unresolved primary node", raw: sampleProxyYAML, options: proxyOptions{PreferredNode: "Third"}},
		{name: "proxy fallback without nodes", raw: "rules: ['MATCH,DIRECT']", options: proxyOptions{Fallback: "proxy"}},
		{name: "shadowing match", raw: "rules: ['MATCH,DIRECT','DOMAIN,example.org,REJECT']"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := compileProxyConfig(context.Background(), []byte(tc.raw), tc.options)
			if err == nil || strings.Contains(err.Error(), "keep-test-credential") {
				t.Fatalf("missing credential-safe rejection: %v", err)
			}
		})
	}
}

func TestProxySubscriptionOnlyDialsPublicNetwork(t *testing.T) {
	const token = "token-must-not-appear"
	for _, host := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254", "100.64.0.1", "[::1]",
		"[::ffff:192.168.69.1]", "[64:ff9b::a00:1]", "[fe80::10%25en0]", "box.local"} {
		_, err := proxySubscriptionURL("https://" + host + "/fixture/?key=" + token)
		if err == nil || strings.Contains(err.Error(), token) {
			t.Fatalf("%s did not produce a credential-safe rejection", host)
		}
	}
	for _, ip := range []string{"1.1.1.1", "2606:4700:4700::1111"} {
		if !proxyPublicAddress(netip.MustParseAddr(ip)) {
			t.Fatalf("known public address blocked: %s", ip)
		}
	}
}

func TestProxyCompileUsesLocalCountryAndGeoSiteData(t *testing.T) {
	candidate, err := compileProxyConfig(t.Context(), []byte(sampleGeoYAML), proxyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var config proxyObject
	if err := json.Unmarshal(candidate.Config, &config); err != nil {
		t.Fatal(err)
	}
	if config["geo-auto-update"] != false || config["geox-url"] != nil || config["geodata-mode"] != nil {
		t.Fatal("source overrode local geo data or update policy")
	}
	if rows, err := proxyStrings(config["rules"].([]any), 10); err != nil || len(rows) != 5 ||
		rows[0] != "GEOIP,CN,DIRECT,no-resolve" || rows[1] != "GEOSITE,cn,DIRECT" ||
		rows[2] != "AND,((DOMAIN-SUFFIX,example.org),(GEOIP,CN)),DIRECT" {
		t.Fatal("GEOIP and GEOSITE rules were not preserved")
	}
}

func TestMihomoChecksCompiledConfig(t *testing.T) {
	binary := os.Getenv("JZ02_TEST_MIHOMO")
	if binary == "" {
		t.Skip("set JZ02_TEST_MIHOMO to the official local Mihomo binary")
	}
	for _, tc := range []struct {
		name, content string
		options       proxyOptions
		localGeo      bool
	}{
		{"inline providers and rule precedence", sampleProxyYAML, proxyOptions{Fallback: "proxy", PreferredNode: "Second"}, false},
		{"encrypted protocols", sampleProtocolYAML, proxyOptions{Fallback: "proxy"}, false},
		{"local GEOIP and GEOSITE data", sampleGeoYAML, proxyOptions{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate, err := compileProxyConfig(t.Context(), []byte(tc.content), tc.options)
			if err != nil {
				t.Fatal(err)
			}
			work := t.TempDir()
			if tc.localGeo {
				geoDir := os.Getenv("JZ02_TEST_MIHOMO_GEO_DIR")
				if geoDir == "" {
					t.Skip("set JZ02_TEST_MIHOMO_GEO_DIR to the verified local geo data folder")
				}
				for _, name := range []string{"Country.mmdb", "GeoSite.dat"} {
					content, err := os.ReadFile(filepath.Join(geoDir, name))
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(work, name), content, 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			config := filepath.Join(work, "config.json")
			if err := os.WriteFile(config, candidate.Config, 0600); err != nil {
				t.Fatal(err)
			}
			check := exec.CommandContext(t.Context(), binary, "-t", "-d", work, "-f", config)
			if output, err := check.CombinedOutput(); err != nil {
				t.Fatalf("official Mihomo rejected generated fixture: %v\n%s", err, output)
			}
		})
	}
}
