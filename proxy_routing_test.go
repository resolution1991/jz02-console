package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestRuleEditPreservesImportedRulesAndRestoresSourceFallback(t *testing.T) {
	imported := []string{"DOMAIN,old.example,DIRECT", "RULE-SET,office,Office", "MATCH,DIRECT"}
	base := storedProxyRules{Rules: imported, OldExtra: "# imported override\n- DOMAIN,old.example,DIRECT", SourceFallback: "Office", ProviderRows: 12, HasProxyGroup: true}
	opts := proxyFormOptions{Fallback: "keep", ExtraRules: "DOMAIN,new.example,Office"}
	req, _ := json.Marshal(proxyPrepareRequest{Routing: &base, Options: opts})
	var out bytes.Buffer
	if err := runProxyPrepare(bytes.NewReader(req), &out); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Rules    []string
		Fallback string
	}
	if err := json.Unmarshal(out.Bytes(), &result); err != nil || !slices.Equal(result.Rules, []string{"DOMAIN,new.example,Office", "RULE-SET,office,Office", "MATCH,Office"}) || result.Fallback != "Office" {
		t.Fatalf("rules did not retain imported precedence: %s", out.Bytes())
	}
	opts.ExtraRules = ""
	base.SourceFallback = ""
	if _, _, err := editStoredRules(base, opts); err == nil {
		t.Fatal("legacy override cannot invent source fallback")
	}
	opts.Fallback = "direct"
	result.Rules, _, _ = editStoredRules(base, opts)
	if !slices.Equal(result.Rules, []string{"RULE-SET,office,Office", "MATCH,DIRECT"}) {
		t.Fatal("explicit edit of legacy configuration failed")
	}
	opts.Fallback = "proxy"
	base.HasProxyGroup = false
	if _, _, err := editStoredRules(base, opts); err == nil {
		t.Fatal("accepted proxy fallback without a group")
	}
}

func TestRuleEditLimitsAndStaleInput(t *testing.T) {
	base := storedProxyRules{Rules: []string{"MATCH,DIRECT"}, SourceFallback: "DIRECT", ProviderRows: proxyMaxRules - 1}
	options := proxyFormOptions{Fallback: "direct", ExtraRules: "DOMAIN,new.example,DIRECT"}
	if _, _, err := editStoredRules(base, options); !errors.Is(err, errProxyRuleLimit) {
		t.Fatalf("ignored existing rule-set size: %v", err)
	}
	for _, rules := range []string{"MATCH,DIRECT", "FINAL,DIRECT", "IP-ASN,100,REJECT", strings.Repeat("x", 32769)} {
		options.ExtraRules = rules
		if _, _, err := editStoredRules(base, options); err == nil {
			t.Fatal("accepted invalid override")
		}
	}
	options.ExtraRules = ""
	base.OldExtra = "DOMAIN,absent.test,DIRECT"
	if _, _, err := editStoredRules(base, options); err == nil {
		t.Fatal("rewrote rules with unverified existing prefix")
	}
}

func TestCompilerStoresOriginalTerminalBeforeOverride(t *testing.T) {
	result, err := compileProxyConfig(t.Context(), []byte(sampleProxyYAML), proxyOptions{Fallback: "direct"})
	if err != nil || result.Meta.Fallback != "DIRECT" || result.Meta.SourceFallback != "Original" {
		t.Fatalf("source/effective terminal not distinguished: %v", err)
	}
}
