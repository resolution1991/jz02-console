package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"time"
)

const proxyWorkerLimit = 16 << 20

// The privileged broker supplies the already-approved rule list without any
// node credentials. Rule-only drafts use the same validator as fresh imports.
type storedProxyRules struct {
	Rules          []string `json:"rules"`
	OldExtra       string   `json:"old_extra"`
	SourceFallback string   `json:"source_fallback"`
	ProviderRows   int      `json:"provider_rows"`
	HasProxyGroup  bool     `json:"has_proxy_group"`
}

func editStoredRules(base storedProxyRules, options proxyFormOptions) ([]string, string, error) {
	old, err := proxyLines(base.OldExtra, proxyMaxRules)
	if err != nil || len(base.Rules) <= len(old) || !slices.Equal(old, base.Rules[:len(old)]) ||
		len(base.Rules) > proxyMaxRules || base.ProviderRows < 0 || base.ProviderRows > proxyMaxRules {
		return nil, "", errors.New("当前规则与记录的导入设置不一致，请重新导入配置。")
	}
	last := base.Rules[len(base.Rules)-1]
	if proxyRuleKind(last) != "MATCH" {
		return nil, "", errors.New("未找到当前配置的兜底规则。")
	}
	source := base.SourceFallback
	if source == "" {
		if options.Fallback == "keep" {
			return nil, "", errors.New("此旧配置未保存订阅原始兜底出口，请选择直连或代理。")
		}
		// A legacy explicit override has already replaced the source fallback.
		// The explicit choice below replaces this effective terminal.
		_, source, _ = strings.Cut(last, ",")
	}
	if !proxyNameValid(source) {
		return nil, "", errors.New("当前配置的兜底出口无效。")
	}
	body := slices.Clone(base.Rules[len(old) : len(base.Rules)-1])
	rules, fallback, err := makeProxyRules(append(body, "MATCH,"+source), proxyOptions{Fallback: options.Fallback, ExtraRules: options.ExtraRules})
	if err == nil && len(rules)+base.ProviderRows > proxyMaxRules {
		err = errProxyRuleLimit
	}
	if err == nil && fallback == proxyDefaultGroup && !base.HasProxyGroup {
		err = errors.New("当前配置没有可用的默认代理策略组。")
	}
	return rules, fallback, err
}

type proxyPrepareRequest struct {
	YAML    string            `json:"yaml"`
	URL     string            `json:"url"`
	Options proxyFormOptions  `json:"options"`
	Routing *storedProxyRules `json:"routing,omitempty"`
}

func validProxyWorkerSuffix(input io.Reader) bool {
	var block [4096]byte
	for {
		n, err := input.Read(block[:])
		if len(bytes.Trim(block[:n], " \r\n\t")) != 0 {
			return false
		}
		if err != nil {
			return err == io.EOF
		}
	}
}

func runProxyPrepare(input io.Reader, output io.Writer) error {
	encode := json.NewEncoder(output)
	fail := func(message string) error {
		return encode.Encode(struct {
			Error string `json:"error"`
		}{message})
	}
	var request proxyPrepareRequest
	frame := &io.LimitedReader{R: input, N: proxyWorkerLimit + 1}
	decoder := json.NewDecoder(frame)
	decoder.DisallowUnknownFields()
	valid := decoder.Decode(&request) == nil &&
		validProxyWorkerSuffix(io.MultiReader(decoder.Buffered(), frame))
	if frame.N == 0 {
		return fail("导入请求超出限制。")
	}
	if !valid {
		return fail("导入请求格式无效。")
	}
	if request.Routing != nil {
		if request.YAML != "" || request.URL != "" {
			return fail("规则编辑不能同时导入新配置。")
		}
		rules, fallback, err := editStoredRules(*request.Routing, request.Options)
		if err != nil {
			return fail(err.Error())
		}
		return encode.Encode(map[string]any{"rules": rules, "fallback": fallback})
	}
	if (strings.TrimSpace(request.YAML) == "") == (request.URL == "") || len(request.URL) > 4096 {
		return fail("请选择一种有效的导入来源。")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	raw := []byte(request.YAML)
	if request.URL != "" {
		fetched, err := fetchProxyImport(ctx, request.URL)
		if err != nil {
			return fail(err.Error())
		}
		raw = fetched
	}
	candidate, err := compileProxyConfig(ctx, raw, proxyOptions{
		Fallback: request.Options.Fallback, PreferredNode: request.Options.PreferredNode, ExtraRules: request.Options.ExtraRules,
	})
	if err != nil {
		return fail(err.Error())
	}
	return encode.Encode(candidate)
}
