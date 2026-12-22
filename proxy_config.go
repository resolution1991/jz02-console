package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

const (
	proxyImportLimit       = 2 << 20
	proxyProviderByteLimit = 3 << 20
	proxyMaxNodes          = 512
	proxyMaxGroups         = 96
	proxyMaxRules          = 12000
	proxyMaxNodeProviders  = 16
	proxyMaxRuleProviders  = 32
	proxyYAMLNodeLimit     = 128000
	proxyYAMLDepthLimit    = 24
	proxyDefaultGroup      = "JZ02-代理"
)

var errProxyRuleLimit = fmt.Errorf("主规则、附加规则和规则集合合计最多 %d 条（含兜底规则）。", proxyMaxRules)

type proxyOptions struct {
	Fallback      string
	PreferredNode string
	ExtraRules    string
}

type proxyCandidate struct {
	Config json.RawMessage `json:"config"`
	Meta   proxyMeta       `json:"meta"`
}

type proxyMeta struct {
	GroupCount     int      `json:"group_count,omitempty"`
	Nodes          int      `json:"nodes"`
	RuleCount      int      `json:"rule_count"`
	Groups         []string `json:"groups"`
	Protocols      []string `json:"protocols"`
	NodeNames      []string `json:"node_names"`
	Fallback       string   `json:"fallback"`
	SourceFallback string   `json:"source_fallback,omitempty"`
	DNSMode        string   `json:"dns_mode,omitempty"`
}

type proxyObject = map[string]any

func compileProxyDNS(source proxyObject) proxyObject {
	dns := proxyObject{
		"enable": true, "listen": "0.0.0.0:15353", "enhanced-mode": "redir-host",
		"ipv6": false, "nameserver": []string{"system"},
	}
	imported, ok := source["dns"].(map[string]any)
	if !ok || proxyString(imported, "enhanced-mode") != "fake-ip" {
		return dns
	}
	dns["enhanced-mode"] = "fake-ip"
	dns["fake-ip-range"] = "198.18.0.1/16"
	dns["fake-ip-ttl"] = 1
	dns["fake-ip-filter-mode"] = "blacklist"
	dns["fake-ip-filter"] = []string{
		"localhost", "+.localhost", "+.local", "+.lan", "+.localdomain",
		"+.home.arpa", "+.in-addr.arpa", "+.ip6.arpa",
	}
	return dns
}

func proxyString(doc proxyObject, field string) string {
	value, _ := doc[field].(string)
	return value
}

func proxyMap(doc proxyObject, field string) (proxyObject, error) {
	if doc[field] == nil {
		return nil, nil
	}
	value, ok := doc[field].(map[string]any)
	if !ok {
		return nil, errors.New("订阅中的配置分段须使用 YAML 键值表。")
	}
	return value, nil
}

func proxyList(doc proxyObject, field string) ([]any, error) {
	if doc[field] == nil {
		return nil, nil
	}
	values, ok := doc[field].([]any)
	if !ok {
		return nil, errors.New("订阅中的节点、分组或规则须使用 YAML 列表。")
	}
	return values, nil
}

func proxyScalar(n *yaml.Node) (any, error) {
	switch n.ShortTag() {
	case "!!str", "!!timestamp":
		return n.Value, nil
	case "!!null":
		return nil, nil
	case "!!bool":
		var value bool
		if n.Decode(&value) == nil {
			return value, nil
		}
	case "!!int":
		var value int64
		if n.Decode(&value) == nil {
			return value, nil
		}
	case "!!float":
		var value float64
		if n.Decode(&value) == nil && !math.IsInf(value, 0) && !math.IsNaN(value) {
			return value, nil
		}
	}
	return nil, errors.New("YAML 包含不支持的数据类型。")
}

func proxyYAMLValue(n *yaml.Node, depth int, budget *int) (any, error) {
	*budget--
	if depth > proxyYAMLDepthLimit || len(n.Content) > *budget {
		return nil, errors.New("YAML 层级或字段数量超过导入限制。")
	}
	switch n.Kind {
	case yaml.MappingNode:
		if n.ShortTag() != "!!map" {
			break
		}
		doc := make(proxyObject, len(n.Content)/2)
		for i := 0; i < len(n.Content); i += 2 {
			*budget--
			key := n.Content[i]
			if key.Kind != yaml.ScalarNode || key.ShortTag() != "!!str" || key.Value == "<<" {
				return nil, errors.New("YAML 键必须为文本，不能使用合并键。")
			}
			if _, exists := doc[key.Value]; exists {
				return nil, errors.New("YAML 包含重复的配置键。")
			}
			value, err := proxyYAMLValue(n.Content[i+1], depth+1, budget)
			if err != nil {
				return nil, err
			}
			doc[key.Value] = value
		}
		return doc, nil
	case yaml.SequenceNode:
		if n.ShortTag() != "!!seq" {
			break
		}
		values := make([]any, 0, len(n.Content))
		for _, element := range n.Content {
			value, err := proxyYAMLValue(element, depth+1, budget)
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
		return values, nil
	case yaml.ScalarNode:
		return proxyScalar(n)
	case yaml.AliasNode:
		return nil, errors.New("请在导入前展开 YAML 别名。")
	}
	return nil, errors.New("YAML 包含不支持的数据类型。")
}

func decodeProxyYAML(raw []byte) (any, error) {
	if len(raw) > proxyImportLimit {
		return nil, errors.New("请使用不超过 2 MiB 的 UTF-8 YAML。")
	}
	raw = bytes.TrimSpace(bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf}))
	if len(raw) == 0 || !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return nil, errors.New("请提供有效的 UTF-8 YAML。")
	}
	reader := yaml.NewDecoder(bytes.NewReader(raw))
	var root, extra yaml.Node
	if err := reader.Decode(&root); err != nil || len(root.Content) != 1 {
		return nil, errors.New("订阅内容不是有效的单文档 YAML。")
	}
	if err := reader.Decode(&extra); err != io.EOF {
		return nil, errors.New("订阅内容须为一个完整的 YAML 文档。")
	}
	budget := proxyYAMLNodeLimit
	return proxyYAMLValue(root.Content[0], 0, &budget)
}

func proxyNameValid(name string) bool {
	return len(name) <= 140 && strings.TrimSpace(name) == name && name != "" &&
		!strings.ContainsRune(name, ',') && strings.IndexFunc(name, unicode.IsControl) == -1
}

var proxyBuiltinNames = map[string]bool{
	"DIRECT": true, "REJECT": true, "REJECT-DROP": true, "PASS": true, "COMPATIBLE": true,
}

var proxyProtocols = map[string]bool{
	"ss": true, "ssr": true, "vmess": true, "vless": true, "trojan": true,
	"hysteria": true, "hysteria2": true, "tuic": true, "wireguard": true,
	"anytls": true, "snell": true, "mieru": true, "shadowquic": true,
	"http": true, "socks5": true, "direct": true, "reject": true,
}

func proxyOptionKey(key string) string {
	return strings.ReplaceAll(strings.ToLower(key), "_", "-")
}

func checkProxyNodeOptions(value any, protocol string, top bool) bool {
	switch options := value.(type) {
	case []any:
		for _, item := range options {
			if !checkProxyNodeOptions(item, protocol, false) {
				return false
			}
		}
	case map[string]any:
		for key, entry := range options {
			switch proxyOptionKey(key) {
			case "routing-mark", "interface-name", "bind-address", "path-in-bundle", "certificate-file",
				"private-key-file", "ca-file", "hosts-file":
				return false
			case "certificate", "private-key", "ca":
				text, ok := entry.(string)
				if !ok {
					return false
				}
				if protocol == "wireguard" && top && proxyOptionKey(key) == "private-key" {
					decoded, err := base64.StdEncoding.DecodeString(text)
					if err != nil || len(decoded) != 32 {
						return false
					}
				} else if !strings.HasPrefix(text, "-----BEGIN ") {
					return false
				} else if block, _ := pem.Decode([]byte(text)); block == nil {
					return false
				}
			}
			if !checkProxyNodeOptions(entry, protocol, false) {
				return false
			}
		}
	}
	return true
}

type proxyCompileState struct {
	nodeNames     []string
	staticRefs    []string
	nodeSeen      map[string]bool
	protocols     map[string]bool
	fallbackNodes map[string]bool
	fetchBytes    int
	ruleCount     int
}

func (s *proxyCompileState) nodes(rows []any, static bool) ([]proxyObject, error) {
	if len(s.nodeSeen)+len(rows) > proxyMaxNodes {
		return nil, fmt.Errorf("订阅最多可导入 %d 个节点。", proxyMaxNodes)
	}
	nodes := make([]proxyObject, 0, len(rows))
	for i, row := range rows {
		node, ok := row.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("第 %d 个节点不是 YAML 键值表。", i+1)
		}
		name, kind := proxyString(node, "name"), proxyString(node, "type")
		if !proxyNameValid(name) || proxyBuiltinNames[name] || name == "GLOBAL" || name == proxyDefaultGroup || s.nodeSeen[name] {
			return nil, fmt.Errorf("第 %d 个节点名称无效、重复或与内置策略冲突。", i+1)
		}
		if !proxyProtocols[kind] {
			return nil, fmt.Errorf("第 %d 个节点的出站协议不在模块支持范围。", i+1)
		}
		for key := range node {
			switch proxyOptionKey(key) {
			case "routing-mark", "interface-name":
				delete(node, key)
			}
		}
		if !checkProxyNodeOptions(node, kind, true) {
			return nil, fmt.Errorf("第 %d 个节点引用了本地密钥文件或设备专用选项。请提供内联密钥。", i+1)
		}
		s.nodeSeen[name] = true
		if kind != "direct" && kind != "reject" {
			s.nodeNames = append(s.nodeNames, name)
			s.protocols[kind] = true
			if static {
				s.staticRefs = append(s.staticRefs, name)
				s.fallbackNodes[name] = true
			}
		}
		nodes = append(nodes, node)
	}
	return nodes, nil
}

func (s *proxyCompileState) fetch(ctx context.Context, url string) ([]byte, error) {
	remaining := min(proxyImportLimit, proxyProviderByteLimit-s.fetchBytes)
	if remaining <= 0 {
		return nil, errors.New("外部规则集与节点集合超过累计导入大小限制。")
	}
	body, err := fetchProxyResource(ctx, url, remaining)
	s.fetchBytes += len(body)
	return body, err
}

func filterProxyFields(source proxyObject, fields ...string) proxyObject {
	out := make(proxyObject, len(fields))
	for _, field := range fields {
		if value, ok := source[field]; ok {
			out[field] = value
		}
	}
	return out
}

func validateProxyFilters(config proxyObject) error {
	for _, key := range []string{"filter", "exclude-filter"} {
		if config[key] == nil {
			continue
		}
		value, ok := config[key].(string)
		if !ok || len(value) > 512 {
			return errors.New("节点筛选表达式无效或长度超出限制。")
		}
		for _, pattern := range strings.Split(value, "`") {
			if _, err := regexp.Compile(pattern); err != nil {
				return errors.New("节点筛选只接受常规正则表达式。请展开含环视或反向引用的筛选。")
			}
		}
	}
	return nil
}

func providerPatterns(provider proxyObject, field string) []*regexp.Regexp {
	patterns := make([]*regexp.Regexp, 0, 2)
	for _, expression := range strings.Split(proxyString(provider, field), "`") {
		patterns = append(patterns, regexp.MustCompile(expression))
	}
	return patterns
}

func materializeProxyNodes(rows []any, provider proxyObject) ([]any, error) {
	if len(rows) > proxyMaxNodes {
		return nil, errors.New("节点集合超过导入数量限制。")
	}
	if err := validateProxyFilters(provider); err != nil {
		return nil, err
	}
	excludeTypes := strings.Split(strings.ToLower(proxyString(provider, "exclude-type")), "|")
	var excludes []*regexp.Regexp
	if proxyString(provider, "exclude-filter") != "" {
		excludes = providerPatterns(provider, "exclude-filter")
	}
	override, err := proxyMap(provider, "override")
	if err != nil {
		return nil, err
	}
	if override["proxy-name"] != nil || override["override-expr"] != nil {
		return nil, errors.New("节点集合包含高级重命名或表达式覆盖。请导出展开后的节点 YAML 再导入。")
	}
	defaults := filterProxyFields(override, "udp", "udp-over-tcp", "tfo", "mptcp", "skip-cert-verify",
		"dialer-proxy", "down", "up", "name-cert-verify", "ip-version")
	prefix, suffix := proxyString(override, "additional-prefix"), proxyString(override, "additional-suffix")
	dialer := proxyString(provider, "dialer-proxy")
	selected := make([]any, 0, len(rows))
	seen := make(map[string]bool, len(rows))
	for _, include := range providerPatterns(provider, "filter") {
		for _, row := range rows {
			node, ok := row.(map[string]any)
			name, kind := proxyString(node, "name"), proxyString(node, "type")
			if !ok || !proxyNameValid(name) || kind == "" {
				return nil, errors.New("节点集合包含无效的节点定义。")
			}
			if seen[name] || slices.Contains(excludeTypes, strings.ToLower(kind)) ||
				!include.MatchString(name) || slices.ContainsFunc(excludes, func(pattern *regexp.Regexp) bool {
				return pattern.MatchString(name)
			}) {
				continue
			}
			selectedNode := maps.Clone(node)
			if dialer != "" {
				selectedNode["dialer-proxy"] = dialer
			}
			maps.Copy(selectedNode, defaults)
			selectedNode["name"] = prefix + name + suffix
			selected = append(selected, selectedNode)
			seen[name] = true
		}
	}
	if len(selected) == 0 {
		return nil, errors.New("节点集合筛选后没有可用节点。")
	}
	return selected, nil
}

func (s *proxyCompileState) proxyProviders(ctx context.Context, providers proxyObject) (proxyObject, []string, error) {
	if len(providers) > proxyMaxNodeProviders {
		return nil, nil, fmt.Errorf("订阅最多可导入 %d 个节点集合。", proxyMaxNodeProviders)
	}
	out := make(proxyObject, len(providers))
	withNodes := make([]string, 0, len(providers))
	for _, name := range slices.Sorted(maps.Keys(providers)) {
		provider, ok := providers[name].(map[string]any)
		if !ok || !proxyNameValid(name) || name == proxyDefaultGroup {
			return nil, nil, errors.New("节点集合必须为有效名称和 YAML 键值表。")
		}
		var rows []any
		var err error
		switch proxyString(provider, "type") {
		case "inline":
			rows, err = proxyList(provider, "payload")
		case "http":
			if proxyString(provider, "age-secret-key") != "" || provider["header"] != nil {
				return nil, nil, errors.New("节点集合需要解密密钥或自定义请求头。请导出含节点的 YAML 再导入。")
			}
			var raw []byte
			raw, err = s.fetch(ctx, proxyString(provider, "url"))
			if err != nil {
				return nil, nil, err
			}
			var doc any
			doc, err = decodeProxyYAML(raw)
			if err != nil {
				return nil, nil, errors.New("节点集合地址须返回含 proxies 的 Mihomo YAML。")
			}
			switch typed := doc.(type) {
			case map[string]any:
				rows, err = proxyList(typed, "proxies")
			case []any:
				rows = typed
			}
		default:
			return nil, nil, errors.New("节点集合须使用 inline 或公开 HTTP(S) 地址。请将本地文件集合展开到 YAML。")
		}
		if err != nil || len(rows) == 0 {
			return nil, nil, errors.New("节点集合中没有可导入的 YAML 节点。")
		}
		rows, err = materializeProxyNodes(rows, provider)
		if err != nil {
			return nil, nil, err
		}
		before := len(s.nodeNames)
		nodes, err := s.nodes(rows, false)
		if err != nil {
			return nil, nil, err
		}
		// The module's fallback must not pick an inline direct or reject node.
		if len(s.nodeNames)-before == len(nodes) {
			withNodes = append(withNodes, name)
			for _, node := range nodes {
				s.fallbackNodes[proxyString(node, "name")] = true
			}
		}
		out[name] = proxyObject{"type": "inline", "payload": nodes}
	}
	return out, withNodes, nil
}

func proxyLines(s string, max int) ([]string, error) {
	var rows []string
	for line := range strings.SplitSeq(s, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "- "))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if len(rows) >= max {
			return nil, errProxyRuleLimit
		}
		if !validProxyRuleText(line) {
			return nil, errors.New("规则须为单行文本且长度有效。")
		}
		rows = append(rows, line)
	}
	return rows, nil
}

func proxyStrings(rows []any, max int) ([]string, error) {
	if len(rows) > max {
		return nil, errProxyRuleLimit
	}
	values := make([]string, 0, len(rows))
	for _, value := range rows {
		row, ok := value.(string)
		if !ok || !validProxyRuleText(row) {
			return nil, errors.New("规则须为单行文本且长度有效。")
		}
		values = append(values, strings.TrimSpace(row))
	}
	return values, nil
}

func validProxyRuleText(rule string) bool {
	return strings.TrimSpace(rule) != "" && len(rule) <= 2048 && utf8.ValidString(rule) &&
		strings.IndexFunc(rule, unicode.IsControl) == -1
}

var externalASNRule = regexp.MustCompile(`(?i)(?:^|\()\s*(?:GEOASN|IP-ASN|SRC-IP-ASN)\s*,`)

func checkProxyASNRules(rules []string) error {
	for _, rule := range rules {
		if externalASNRule.MatchString(rule) {
			return errors.New("本模块未安装 ASN 数据库。请用 IP-CIDR 或已展开的 RULE-SET 替换 ASN 规则。")
		}
	}
	return nil
}

func (s *proxyCompileState) ruleProviders(ctx context.Context, providers proxyObject) (proxyObject, error) {
	if len(providers) > proxyMaxRuleProviders {
		return nil, fmt.Errorf("订阅最多可导入 %d 个规则集合。", proxyMaxRuleProviders)
	}
	out := make(proxyObject, len(providers))
	for _, name := range slices.Sorted(maps.Keys(providers)) {
		remaining := proxyMaxRules - s.ruleCount
		provider, ok := providers[name].(map[string]any)
		if !ok || !proxyNameValid(name) {
			return nil, errors.New("规则集合必须为有效名称和 YAML 键值表。")
		}
		behavior := proxyString(provider, "behavior")
		if behavior != "domain" && behavior != "ipcidr" && behavior != "classical" {
			return nil, errors.New("规则集合须指定 domain、ipcidr 或 classical 类型。")
		}
		var rules []string
		switch proxyString(provider, "type") {
		case "inline":
			rows, err := proxyList(provider, "payload")
			if err != nil {
				return nil, err
			}
			rules, err = proxyStrings(rows, remaining)
			if err != nil {
				return nil, err
			}
		case "http":
			format := proxyString(provider, "format")
			if format != "" && format != "yaml" && format != "text" {
				return nil, errors.New("规则集合订阅须返回 YAML 或纯文本，请将 MRS 等规则转换后再导入。")
			}
			if provider["header"] != nil {
				return nil, errors.New("规则集合需要自定义请求头。请导出含规则的 YAML 再导入。")
			}
			raw, err := s.fetch(ctx, proxyString(provider, "url"))
			if err != nil {
				return nil, err
			}
			if format == "text" {
				rules, err = proxyLines(string(raw), remaining)
				if err != nil {
					return nil, err
				}
			} else {
				value, err := decodeProxyYAML(raw)
				if err != nil {
					return nil, err
				}
				var rows []any
				switch typed := value.(type) {
				case map[string]any:
					rows, err = proxyList(typed, "payload")
				case []any:
					rows = typed
				}
				if err != nil {
					return nil, err
				}
				rules, err = proxyStrings(rows, remaining)
				if err != nil {
					return nil, err
				}
			}
		default:
			return nil, errors.New("规则集合须使用 inline 或公开 HTTP(S) 地址。请将本地文件集合展开到 YAML。")
		}
		if len(rules) == 0 {
			return nil, errors.New("规则集合为空。")
		}
		if behavior == "classical" {
			if err := checkProxyASNRules(rules); err != nil {
				return nil, err
			}
		}
		s.ruleCount += len(rules)
		out[name] = proxyObject{"type": "inline", "behavior": behavior, "payload": rules}
	}
	return out, nil
}

func (s *proxyCompileState) groups(rows []any, providers proxyObject) ([]proxyObject, []string, error) {
	if len(rows) > proxyMaxGroups {
		return nil, nil, fmt.Errorf("订阅最多可导入 %d 个代理策略组。", proxyMaxGroups)
	}
	groups := make([]proxyObject, 0, len(rows)+1)
	names := make([]string, 0, len(rows)+1)
	seen := make(map[string]bool, len(rows))
	for i, value := range rows {
		group, ok := value.(map[string]any)
		name, kind := proxyString(group, "name"), proxyString(group, "type")
		if !ok || !proxyNameValid(name) || name == proxyDefaultGroup ||
			proxyBuiltinNames[name] || s.nodeSeen[name] || seen[name] || providers[name] != nil {
			return nil, nil, fmt.Errorf("第 %d 个策略组名称或格式无效，或与节点和策略冲突。", i+1)
		}
		switch kind {
		case "select", "url-test", "fallback", "load-balance":
		default:
			return nil, nil, fmt.Errorf("第 %d 个策略组类型不受支持。", i+1)
		}
		chosen := filterProxyFields(group, "name", "type", "proxies", "use", "default-selected",
			"empty-fallback", "disable-udp", "include-all", "include-all-proxies", "include-all-providers",
			"filter", "exclude-filter", "exclude-type", "strategy", "hash-key", "tolerance")
		if err := validateProxyFilters(chosen); err != nil {
			return nil, nil, err
		}
		if kind != "select" {
			chosen["url"] = "https://cp.cloudflare.com/generate_204"
			chosen["expected-status"] = "204"
			chosen["interval"] = 1800
			chosen["timeout"] = 3000
			chosen["lazy"] = true
		}
		seen[name] = true
		names = append(names, name)
		groups = append(groups, chosen)
	}
	return groups, names, nil
}

func proxyRuleKind(rule string) string {
	kind, _, _ := strings.Cut(rule, ",")
	return strings.ToUpper(strings.TrimSpace(kind))
}

func makeProxyRules(imported []string, options proxyOptions) ([]string, string, error) {
	if len(options.ExtraRules) > 32<<10 {
		return nil, "", errors.New("附加规则超过 32 KiB。")
	}
	extra, err := proxyLines(options.ExtraRules, proxyMaxRules-len(imported))
	if err != nil {
		return nil, "", err
	}
	if err := checkProxyASNRules(extra); err != nil {
		return nil, "", err
	}
	if err := checkProxyASNRules(imported); err != nil {
		return nil, "", err
	}
	rules := make([]string, 0, len(imported)+len(extra)+1)
	for _, rule := range extra {
		kind := proxyRuleKind(rule)
		if !strings.ContainsRune(rule, ',') || kind == "MATCH" || kind == "FINAL" {
			return nil, "", errors.New("附加规则须为逐行的 Mihomo 分流规则。请在默认策略中设置兜底行为。")
		}
		rules = append(rules, rule)
	}
	var terminal string
	for _, rule := range imported {
		switch proxyRuleKind(rule) {
		case "MATCH", "FINAL":
			if terminal != "" {
				return nil, "", errors.New("导入规则须只有一个兜底规则。")
			}
			_, target, ok := strings.Cut(rule, ",")
			target = strings.TrimSpace(target)
			if !ok || !proxyNameValid(target) {
				return nil, "", errors.New("导入规则的兜底策略格式有误。")
			}
			terminal = target
		default:
			if terminal != "" {
				return nil, "", errors.New("兜底规则必须位于导入列表末尾。")
			}
			rules = append(rules, rule)
		}
	}
	switch options.Fallback {
	case "direct":
		terminal = "DIRECT"
	case "proxy":
		terminal = proxyDefaultGroup
	case "", "keep":
		if terminal == "" {
			terminal = "DIRECT"
		}
	default:
		return nil, "", errors.New("默认流量策略无效。")
	}
	if len(rules) >= proxyMaxRules {
		return nil, "", errProxyRuleLimit
	}
	return append(rules, "MATCH,"+terminal), terminal, nil
}

func compileProxyConfig(ctx context.Context, raw []byte, options proxyOptions) (proxyCandidate, error) {
	var result proxyCandidate
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	value, err := decodeProxyYAML(raw)
	if err != nil {
		return result, err
	}
	source, ok := value.(map[string]any)
	if !ok {
		if rules, list := value.([]any); list {
			source = proxyObject{"rules": rules}
		} else {
			return result, errors.New("订阅须返回含节点或规则的 Mihomo YAML。")
		}
	}
	staticRows, err := proxyList(source, "proxies")
	if err != nil {
		return result, err
	}
	if source["payload"] != nil && source["rules"] == nil {
		source["rules"] = source["payload"]
	}
	ruleRows, err := proxyList(source, "rules")
	if err != nil {
		return result, err
	}
	groupRows, err := proxyList(source, "proxy-groups")
	if err != nil {
		return result, err
	}
	providerDefs, err := proxyMap(source, "proxy-providers")
	if err != nil {
		return result, err
	}
	ruleProviderDefs, err := proxyMap(source, "rule-providers")
	if err != nil {
		return result, err
	}
	if len(staticRows)+len(ruleRows)+len(providerDefs)+len(ruleProviderDefs) == 0 && strings.TrimSpace(options.ExtraRules) == "" {
		return result, errors.New("订阅没有可用的节点或规则。请提供 Mihomo YAML 格式的订阅。")
	}
	importedRules, err := proxyStrings(ruleRows, proxyMaxRules)
	if err != nil {
		return result, err
	}
	rules, fallback, err := makeProxyRules(importedRules, options)
	if err != nil {
		return result, err
	}
	state := proxyCompileState{
		nodeSeen: make(map[string]bool), protocols: make(map[string]bool),
		fallbackNodes: make(map[string]bool), nodeNames: []string{},
		ruleCount: len(rules),
	}
	proxies, err := state.nodes(staticRows, true)
	if err != nil {
		return result, err
	}
	providers, providersWithNodes, err := state.proxyProviders(ctx, providerDefs)
	if err != nil {
		return result, err
	}
	ruleProviders, err := state.ruleProviders(ctx, ruleProviderDefs)
	if err != nil {
		return result, err
	}
	groups, groupNames, err := state.groups(groupRows, providers)
	if err != nil {
		return result, err
	}
	if len(state.staticRefs)+len(providersWithNodes) != 0 {
		if options.PreferredNode != "" && !state.fallbackNodes[options.PreferredNode] {
			return result, errors.New("首选节点不在导入的节点列表中。")
		}
		group := proxyObject{"name": proxyDefaultGroup, "type": "select", "empty-fallback": "REJECT"}
		if len(state.staticRefs) > 0 {
			group["proxies"] = state.staticRefs
		}
		if len(providersWithNodes) > 0 {
			group["use"] = providersWithNodes
		}
		if options.PreferredNode != "" {
			group["default-selected"] = options.PreferredNode
		}
		groups = append(groups, group)
		groupNames = append(groupNames, proxyDefaultGroup)
	} else if fallback == proxyDefaultGroup || options.PreferredNode != "" {
		return result, errors.New("当前订阅没有用于默认代理的有效节点。")
	}

	dns := compileProxyDNS(source)
	compiled := proxyObject{
		"mode": "rule", "interface-name": "wwan0", "ipv6": false,
		"log-level": "silent", "find-process-mode": "off",
		"geo-auto-update": false, "geodata-loader": "memconservative",
		"profile": proxyObject{"store-selected": false, "store-fake-ip": false},
		"dns":     dns,
		"listeners": []proxyObject{{"name": "jz02-tproxy", "type": "tproxy",
			"listen": "127.0.0.1", "port": 17895, "udp": true}},
		"rules": rules,
	}
	if len(proxies) != 0 {
		compiled["proxies"] = proxies
	}
	if len(groups) != 0 {
		compiled["proxy-groups"] = groups
	}
	if len(providers) != 0 {
		compiled["proxy-providers"] = providers
	}
	if len(ruleProviders) != 0 {
		compiled["rule-providers"] = ruleProviders
	}
	rawConfig, err := json.Marshal(compiled)
	if err != nil || len(rawConfig) > proxyImportLimit {
		return result, errors.New("生成的代理配置超过运行大小限制。")
	}
	protocols := append([]string{}, slices.Sorted(maps.Keys(state.protocols))...)
	// makeProxyRules has already verified that any source fallback is last.
	sourceFallback := "DIRECT"
	if n := len(importedRules); n > 0 {
		last := importedRules[n-1]
		if kind := proxyRuleKind(last); kind == "MATCH" || kind == "FINAL" {
			_, terminal, _ := strings.Cut(last, ",")
			sourceFallback = strings.TrimSpace(terminal)
		}
	}
	meta := proxyMeta{SourceFallback: sourceFallback, Nodes: len(state.nodeNames), RuleCount: state.ruleCount, Groups: groupNames,
		Protocols: protocols, NodeNames: state.nodeNames, Fallback: fallback, DNSMode: proxyString(dns, "enhanced-mode")}
	return proxyCandidate{Config: rawConfig, Meta: meta}, nil
}
